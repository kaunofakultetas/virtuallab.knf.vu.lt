package labnet

// The policy API, on a Unix socket only the backend can reach:
//   PUT /policy   replace the policy (full snapshot, never a diff)
//   GET /policy   the live snapshot, as it was received
//   GET /status   live revision and per-port counters
//   GET /metrics  the same counters in Prometheus text format
//   GET /ports/{tap}/log  a port's recent decisions and the flows it started
// The backend compares /status's revision with the one it expects and
// pushes again when they differ, so labnet never fetches anything.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
)

type Status struct {
	Revision   string                `json:"revision"`
	Generation int64                 `json:"generation"`
	Ports      map[string]PortStatus `json:"ports"`
}

type PortStatus struct {
	Ifindex int               `json:"ifindex"`
	RX      uint64            `json:"rx"`
	TX      uint64            `json:"tx"`
	Drops   map[string]uint64 `json:"drops,omitempty"` // non-zero counters only
}

func (d *daemon) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /policy", d.putPolicy)
	mux.HandleFunc("GET /policy", d.getPolicy)
	mux.HandleFunc("GET /status", d.getStatus)
	mux.HandleFunc("GET /metrics", d.getMetrics)
	mux.HandleFunc("GET /ports/{tap}/log", d.getLog)
	return mux
}

// Every port, labnet-access first.
func (d *daemon) allPorts() []*port {
	ports := []*port{d.access}
	for _, p := range *d.ports.Load() {
		ports = append(ports, p)
	}
	return ports
}

func (d *daemon) putPolicy(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxPolicyBytes))
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": err.Error()})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	p, err := d.store.put(raw)
	switch {
	case errors.Is(err, errInvalid):
		d.log.Warn("policy rejected", "err", err)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	case errors.Is(err, errStale):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	case err != nil:
		d.log.Error("saving the policy failed; the previous one stays live", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	d.log.Info("policy live", "revision", p.Revision, "generation", p.Generation, "groups", len(p.Groups), "vms", len(p.ByTap))
	d.kickAttach()
	d.recheck(p)
	writeJSON(w, http.StatusOK, map[string]any{"revision": p.Revision, "generation": p.Generation})
}

func (d *daemon) getPolicy(w http.ResponseWriter, r *http.Request) {
	p := d.store.cur.Load()
	if p == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no policy"})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("ETag", `"`+p.Revision+`"`)
	w.Write(p.Raw)
}

func (d *daemon) getStatus(w http.ResponseWriter, r *http.Request) {
	s := Status{Ports: map[string]PortStatus{}}
	if p := d.store.cur.Load(); p != nil {
		s.Revision, s.Generation = p.Revision, p.Generation
	}
	for _, p := range d.allPorts() {
		ps := PortStatus{Ifindex: p.ifindex, RX: p.rx.Load(), TX: p.tx.Load()}
		for r := range nReasons {
			if n := p.drops[r].Load(); n != 0 {
				if ps.Drops == nil {
					ps.Drops = map[string]uint64{}
				}
				ps.Drops[r.String()] = n
			}
		}
		s.Ports[p.name] = ps
	}
	writeJSON(w, http.StatusOK, s)
}

// Prometheus text format 0.0.4. Port names match lnt-[a-z0-9]+ or are
// labnet-access and reasons are fixed words, so nothing needs escaping. The
// backend serves these on its own /metrics; Prometheus cannot scrape a Unix
// socket.
func (d *daemon) getMetrics(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	ports := d.allPorts()
	fmt.Fprint(w, "# HELP labnet_drops_total Frames and connections labnet refused, by port and reason.\n# TYPE labnet_drops_total counter\n")
	for _, p := range ports {
		for r := range nReasons {
			if n := p.drops[r].Load(); n != 0 {
				fmt.Fprintf(w, "labnet_drops_total{port=%q,reason=%q} %d\n", p.name, r.String(), n)
			}
		}
	}
	fmt.Fprint(w, "# HELP labnet_rx_frames_total Frames read from a port.\n# TYPE labnet_rx_frames_total counter\n")
	for _, p := range ports {
		fmt.Fprintf(w, "labnet_rx_frames_total{port=%q} %d\n", p.name, p.rx.Load())
	}
	fmt.Fprint(w, "# HELP labnet_tx_frames_total Frames written to a port.\n# TYPE labnet_tx_frames_total counter\n")
	for _, p := range ports {
		fmt.Fprintf(w, "labnet_tx_frames_total{port=%q} %d\n", p.name, p.tx.Load())
	}
	fmt.Fprint(w, "# HELP labnet_access_frames_total Frames Access sent to a VM: its sessions in use.\n# TYPE labnet_access_frames_total counter\n")
	for _, p := range ports {
		if !p.tun {
			fmt.Fprintf(w, "labnet_access_frames_total{port=%q} %d\n", p.name, p.fromAccess.Load())
		}
	}
	fmt.Fprintf(w, "# HELP labnet_proxy_connections Open connections through the egress proxy.\n# TYPE labnet_proxy_connections gauge\nlabnet_proxy_connections %d\n", d.proxyConns.Load())
}

func (d *daemon) getLog(w http.ResponseWriter, r *http.Request) {
	for _, p := range d.allPorts() {
		if p.name == r.PathValue("tap") {
			writeJSON(w, http.StatusOK, p.log.snapshot())
			return
		}
	}
	writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such port"})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

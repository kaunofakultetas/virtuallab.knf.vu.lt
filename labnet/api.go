package labnet

// The policy API, on a Unix socket only the backend can reach:
//   PUT /policy   replace the policy (full snapshot, never a diff)
//   GET /policy   the live snapshot, as it was received
//   GET /status   live revision and per-port counters
// The backend compares /status's revision with the one it expects and
// pushes again when they differ, so labnet never fetches anything.

import (
	"encoding/json"
	"errors"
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
	return mux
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
	ports := []*port{d.access}
	for _, p := range *d.ports.Load() {
		ports = append(ports, p)
	}
	for _, p := range ports {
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

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

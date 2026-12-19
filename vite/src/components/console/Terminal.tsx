// -----------------------------------------------------------
//  [*] Components — a terminal over one websocket
//
//  xterm.js, fitted to its box, connected to `url`. Keys go
//  out as binary frames and whatever arrives is drawn, so it
//  serves both the serial console (raw bytes from Incus) and
//  the SSH terminal (the ssh-bridge). The size is sent as
//  ?cols&rows on connect and, with `resize`, as a JSON text
//  frame {"cols","rows"} whenever the box changes (a VM's
//  serial port has no size, so the serial console skips it).
//
//  Used by:
//    - pages/Console.tsx — the serial and SSH views
// -----------------------------------------------------------

import { useEffect, useRef } from "react";
import { Terminal as XTerm } from "@xterm/xterm";
import { FitAddon } from "@xterm/addon-fit";
import "@xterm/xterm/css/xterm.css";


interface TerminalProps {
    url: string; // ws:// or wss://
    resize?: boolean;
    onClose: (reason: string) => void;
}

export function Terminal({ url, resize = false, onClose }: TerminalProps) {
    const box = useRef<HTMLDivElement>(null);
    // The latest callback, without reconnecting when the parent re-renders.
    const closed = useRef(onClose);
    useEffect(() => {
        closed.current = onClose;
    }, [onClose]);

    useEffect(() => {
        const term = new XTerm({
            cursorBlink: true,
            fontFamily: "ui-monospace, Menlo, Consolas, monospace",
            fontSize: 14,
            theme: { background: "#000000" },
        });
        const fit = new FitAddon();
        term.loadAddon(fit);
        term.open(box.current!);
        fit.fit();

        const ws = new WebSocket(`${url}${url.includes("?") ? "&" : "?"}cols=${term.cols}&rows=${term.rows}`);
        ws.binaryType = "arraybuffer";
        const encoder = new TextEncoder();
        ws.onmessage = (e) => term.write(typeof e.data === "string" ? e.data : new Uint8Array(e.data));
        ws.onclose = (e) => closed.current(e.reason || "The connection closed.");
        ws.onopen = () => term.focus();

        const input = term.onData((d) => ws.readyState === WebSocket.OPEN && ws.send(encoder.encode(d)));
        const sized = term.onResize(({ cols, rows }) => {
            if (resize && ws.readyState === WebSocket.OPEN) ws.send(JSON.stringify({ cols, rows }));
        });
        const observer = new ResizeObserver(() => fit.fit());
        observer.observe(box.current!);

        return () => {
            ws.onclose = null;
            ws.close();
            observer.disconnect();
            input.dispose();
            sized.dispose();
            term.dispose();
        };
    }, [url, resize]);

    return <div ref={box} style={{ flex: 1, minHeight: 0, padding: 4, background: "#000" }} />;
}

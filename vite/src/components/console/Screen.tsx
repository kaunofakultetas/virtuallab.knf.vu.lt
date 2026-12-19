// -----------------------------------------------------------
//  [*] Components — a VM's screen over SPICE
//
//  The vendored spice-html5 (lib/spice) draws the screen in
//  #spice-screen, opening one websocket per SPICE channel on
//  `url`; the backend pipes each to the VM's Incus VGA
//  console. spice-html5 keeps its connection in
//  window.spice_connection, which its resize helper reads.
//  Without spice-vdagent in the guest the screen keeps its
//  own resolution, and the canvas is scaled down to fit (the
//  vendored copy scales the mouse with it).
//
//  Used by:
//    - pages/Console.tsx — the screen view
// -----------------------------------------------------------

import { useEffect, useRef } from "react";
import { handle_resize, SpiceMainConn } from "@/lib/spice/src/main.js";

declare global {
    interface Window {
        spice_connection?: SpiceMainConn;
    }
}

interface ScreenProps {
    url: string;
    onClose: (reason: string) => void;
}

export function Screen({ url, onClose }: ScreenProps) {
    const closed = useRef(onClose);
    useEffect(() => {
        closed.current = onClose;
    }, [onClose]);

    useEffect(() => {
        const conn = new SpiceMainConn({
            uri: url,
            screen_id: "spice-screen",
            onerror: () => closed.current("The screen connection closed."),
            onsuccess: handle_resize,
            onagent: handle_resize,
        });
        window.spice_connection = conn;
        window.addEventListener("resize", handle_resize);
        return () => {
            window.removeEventListener("resize", handle_resize);
            try {
                conn.stop();
            } catch {
                // already closed
            }
            window.spice_connection = undefined;
        };
    }, [url]);

    return (
        <div id="spice-area" style={{ flex: 1, minHeight: 0, overflow: "auto", background: "#000" }}>
            <div id="spice-screen" className="spice-screen" />
        </div>
    );
}

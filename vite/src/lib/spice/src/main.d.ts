// Types for the part of spice-html5 (main.js) the console page uses.

export interface SpiceMainConnOptions {
    uri: string; // the websocket every channel opens
    screen_id: string; // the element the screen is drawn in
    onerror?: (e: Event | Error | string) => void;
    onsuccess?: () => void;
    onagent?: () => void; // the guest's spice-vdagent connected (resize works)
}

export class SpiceMainConn {
    constructor(options: SpiceMainConnOptions);
    stop(): void;
}

export function handle_resize(): void;
export function sendCtrlAltDel(sc: SpiceMainConn): void;

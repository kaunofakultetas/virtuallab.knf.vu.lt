# spice-html5 (vendored)

The browser SPICE client that draws a VM's screen on the console page
(`src/pages/Console.tsx`). It speaks raw SPICE over websockets; the backend
pipes each one to the VM's Incus VGA console (`backend/src/sessions.ts`).

- **Source:** `src/lib/spice` of [canonical/lxd-ui](https://github.com/canonical/lxd-ui)
  at commit `0f0d9c3c28b71698ac4f98f7096429d106aeda72` (2026-12-18). That copy
  is upstream [spice-html5](https://gitlab.freedesktop.org/spice/spice-html5)
  with fixes for keyboards, scaling, the mouse and error handling.
- **Licence:** LGPL-3.0-or-later (`COPYING.LESSER`, which builds on the GPL-3.0
  in `COPYING`), as each file's header says. `src/thirdparty/` keeps the
  BSD-style licences in its files.
- **Left out:** the build files, the sample pages and
  `thirdparty/browser-es-module-loader` (for browsers without ES modules).
- **Added here:** `src/main.d.ts`, the types for the part of the API the
  console page uses.

Update by copying the directory again from a newer lxd-ui commit and changing
the commit above. Do not edit the JavaScript here.

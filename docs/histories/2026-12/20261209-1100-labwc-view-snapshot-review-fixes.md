# History: Harden Labwc view snapshots

- **Date**: 2026-12-09
- **Request**: Address review findings in the Labwc geometry IPC exporter before merging the computer-use geometry feature.
- **Changes**:
  - Export all mapped `server->views` entries, including non-focusable managed XWayland views, instead of using the focusability-filtering iterator.
  - Correct the IPC contract: array order is managed-view linked-list order only; it does not represent scene stacking or occlusion. Clarify that `visible` is eligibility/mapping state, not a guarantee of unobscured pixels, and that layer-shell/popups/override-redirect/menu nodes are not represented.
  - Refresh metadata after configuration/theme/workspace reconfiguration.
  - Use instance-specific runtime snapshots (`views-<pid>.json`); restrict and verify the runtime directory and only remove a snapshot if its top-level PID still belongs to this compositor.
  - Replace malformed UTF-8 in exported metadata strings with U+FFFD so every snapshot remains valid JSON.
  - Teach the Linux runtime to select the unique live snapshot matching `WAYLAND_DISPLAY`, reject ambiguous live matches, and verify compositor PID liveness. Explicit test override paths continue to work.
  - Add a C regression for invalid UTF-8 JSON escaping and Go regressions for selecting the matching live compositor snapshot.
  - Update Linux architecture docs to describe the optional instance snapshot path, compositor/session matching, and the screen-crop versus unobscured-capture boundary.
- **Verification**:
  - `checkpatch` on changed C files and `git diff --check` pass.
  - `sh tests/run-font-buffer-tests.sh`: 131 assertions pass.
  - Linux runtime `go test ./...` passes.
  - On K3DEB1-3, ASAN/UBSAN enabled build succeeds and Meson test suite passes 6/6.
  - On K3DEB1-3, the isolated helper suite passes including the new UTF-8 test; two concurrent headless compositor instances produce distinct 0600 snapshot files, and one instance's shutdown leaves the other's file intact.
- **Limitations**: The snapshot intentionally does not contain the complete Wayland scene graph, actual scene z-order, or occlusion data. Screenshot crop remains a screen-region capture and may include covering content.

## Follow-up review

- Require a unique window match after applying the process ID and exact title when supplied.
- Omit the image when window capture is unverified. Labwc geometry remains available for coordinate mapping. Single-window requests do not run grim.
- Use metadata from the successfully published inode for shutdown cleanup. A pre-existing or replacement FIFO is left intact.

## Screenshot coordinates and keyboard focus

- Report unavailable screenshots separately from explicit opt-out. Coordinate clicks and drags require a screenshot and recheck its window identity and bounds before dispatch.
- Map AT-SPI positions from the labwc client area.
- Require confirmed activation before sending Wayland keyboard input. Regression tests use isolated D-Bus and Wayland fixtures, including an accepted focus request that leaves the window inactive.

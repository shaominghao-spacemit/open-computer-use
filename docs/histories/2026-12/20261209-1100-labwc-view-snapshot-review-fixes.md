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
- Reject global keyboard input on Wayland until the runtime can verify the actual recipient at dispatch time. An app can remain activated while a layer-shell surface owns the keyboard; an asynchronous focus snapshot is not authorization.
- Refuse physical Wayland pointer fallbacks because the runtime cannot verify the surface below the pointer; retain AT-SPI semantic element actions.
- Read per-output `zxdg_output_v1` logical positions and sizes for absolute pointer extents, including fractional scale and rotation; refuse missing layouts and gaps.
- Correct IPC documentation to state idle coalescing with synchronous event-loop file I/O.

## Socket identity follow-up

- Resolve relative display names under `XDG_RUNTIME_DIR` and compare complete socket paths. An absolute path to the same socket matches, but a same-named socket in a different directory does not.
- Use Linux `SO_PEERCRED` to select the socket peer's `views-<pid>.json`, then check the PID inside the file. A live non-peer PID no longer participates in snapshot selection. The explicit test override is unchanged.
- Verify both checks against temporary Unix listeners, including a stale snapshot that names a live non-peer process.

## Bounded snapshot reads

- Open labwc snapshots with `O_NONBLOCK` and check the opened descriptor before reading. Only regular files up to 4 MiB are accepted, including for the explicit override. A bounded read enforces the limit even if the file grows after the metadata check.
- Invalid snapshot files make labwc geometry unavailable without failing an AT-SPI semantic action. Regression tests cover a FIFO with no writer and valid JSON at and above the size limit.

## Targeted-click diagnostic

- Add `labwc-test-click` for isolated fixtures with known content-local coordinates. It accepts only a private inherited Unix socket and verifies the snapshot, layout rectangle, and click channel's compositor PID before sending input. This does not change the public click or drag tools.
- Do not retry on a lost or invalid click acknowledgement; report unknown delivery. The compositor acknowledgement does not verify application behavior.
- Linux Go tests, `go vet`, and the protocol race test passed. The labwc headless fixture also passed on the local ASAN/UBSAN build and on K3 RISC-V: the two intended windows each received exactly one press/release pair at the requested point, with no additional button events from rejected requests.

## Window capture diagnostic

- `labwc-test-capture` checks the capture channel's compositor PID against the Wayland socket peer and checks the requested window and client area against the instance snapshot. It validates reply dimensions, descriptor count and the sealed buffer before writing PNG to stdout.
- The opt-in fixture decoded PNGs in memory and checked every pixel of both overlapping synthetic windows on the local ASAN/UBSAN build and on K3 RISC-V. Stale geometry produced no PNG. Go tests and `go vet` passed, including a race run of the capture and click protocol tests.
- The diagnostic does not change the public screenshot or input tools. A diagnostic PNG does not authorize a click; a compositor-issued observation token is still needed for screenshot-based input.

## Observation-bound click diagnostic

- `labwc-test-observed-click` adopts both private channels, keeps the compositor-issued observation token in the process, and returns a length-prefixed PNG. The launcher may then send one image-relative point. The diagnostic refuses invalid points or a mismatched compositor and never falls back to global input.
- The headless fixture checks the returned image before sending the point. On local ASAN/UBSAN and K3 RISC-V, each valid click reached its intended synthetic window, and covered points and expired observations added no button events.
- The public screenshot, click, and drag tools are unchanged by this diagnostic. The prototype returns logical window-root pixels over separate launcher-provided channels.

## Controlled labwc MCP session

- A trusted launcher can explicitly start `mcp --labwc-capture-fd FD --labwc-click-fd FD` with separate inherited sockets. There is no automatic discovery or fallback to an output screenshot or global pointer. Plain `mcp` is unchanged.
- `get_app_state` identifies a unique native window by the AT-SPI owner's PID and exact title and returns its isolated PNG with an `observation_id` when the observation is still fresh. Coordinate `click` accepts that ID with one integer pixel point and queues one left press/release. The compositor token stays private; fresh observation is required after another snapshot, action, expiry, or an ambiguous delivery. The two-second maximum is an experimental constraint, including transport and caller latency.
- Run `python3 scripts/tests/linux-labwc-mcp-smoke.py --labwc LABWC --ocu OCU` with a compatible labwc and OCU build, `dbus-run-session`, PyGObject/GTK 3, and Pillow. The script starts a private headless compositor and a new D-Bus session. A synthetic GTK window recorded exactly one press/release at the pixel selected from the PNG, with missing, replaced, reused, and expired IDs rejected. This passed locally and on K3 RISC-V without using the running LXQt session. Drag and keyboard gates remain unchanged.

## Fractional output scale and rotation

- Add `--wlr-randr PATH` to the isolated MCP smoke to test a 1.25x, 90-degree headless output. The fixture checks two asymmetric PNG pixels, rejects the pre-change observation within its lifetime, and checks the exact GTK press/release coordinates before and after the change. The local sanitizer build and native K3 RISC-V build both passed.
- At this stage labwc normalized bounded integer-scale SHM root buffers to logical client-area pixels. The same screenshot coordinates still identified the same surface point, independently of the output transform. That version refused all viewports; see the later Qt acceptance below.

## Same-window drag in controlled MCP

- Controlled `drag` requires the same kind of one-use `observation_id` as coordinate `click`, with two distinct integer points in the observed image and at most 2048 logical pixels of movement per axis. It uses the private `LBD1` request; the compositor checks the same-root path before pressing and queues motion and release in one callback. It cannot perform cross-window drag-and-drop or retry an uncertain delivery.
- Add `--drag` to the isolated MCP smoke and use a labwc build that supports `LBD1`. On both local ASAN/UBSAN and K3 RISC-V with the 1.25x/90-degree output, GTK received the expected press, held motion and release, followed by a successful click. A missing, invalid, or replayed observation produced no extra buttons. The default runtime and keyboard gate are unchanged.

## Focus-verified keyboard in controlled MCP

- An optional `--labwc-keyboard-fd FD` accepts a third, distinct inherited socket. With this channel enabled, `press_key` requires the screenshot's one-use `observation_id`. The compositor verifies the observed root is still the actual keyboard recipient and resolves the key against the current layout. It does not change focus. A refusal or ambiguous acknowledgement never falls back to another input path.
- The private channel supports printable ASCII and selected navigation/function keys, with modifiers supported by the current keymap. Use explicit `Ctrl` or `Win`; Command aliases with context-dependent semantics are refused. Existing AT-SPI text operations and sessions without the third channel keep their previous behavior.
- Add `--keyboard` to the isolated MCP smoke. Local ASAN/UBSAN and native K3 RISC-V runs with `--drag` and the 1.25x/90-degree output verified balanced `Ctrl+a`, `Shift+a`, and `b` events, restoration of modifiers, and refusal after a second synthetic window took focus. No event reached the second window on the refused request.

## Release selection and rollback rehearsal

- The [staging and rollback procedure](../../linux-labwc-release.md) selects one verified version directory for the labwc/OCU pair, without changing an installed executable or running session. The selector checks the expected prior selection and both trusted artifact digests before changing `current` atomically.
- K3 RISC-V rehearsal selected the keyboard-capable candidate, passed the full isolated GTK smoke, then rolled back to the prior drag-capable pair and passed its smoke. Both system compositor binaries retained their original hashes. No production SDDM/LXQt switch or real-session acceptance was performed.

## Unicode text acceptance

- The `--text` smoke option adds a separate synthetic GTK entry. It refuses a write before the app snapshot, then verifies a single exact write containing CJK, an accented letter, and an emoji using both the GTK change event and AT-SPI read-back. No additional text or key event is expected.
- Local sanitizer and K3 native headless runs passed alongside scaled/rotated capture, click, drag and targeted-key checks. This exercises the existing AT-SPI text path without changing or introducing an input fallback.

## Controlled stdio launcher

- Pin one previously verified release pair for the entire session. The launcher verifies the new compositor's snapshot and kernel socket credentials before attaching OCU, and hands off only the explicitly permitted private descriptors. It never installs a desktop session or opens an MCP listener.
- Four isolated tests cover the readiness identity gates. The full GTK smoke through the launcher passed locally and on K3 RISC-V, including rejection of an unexpected selected release and cleanup of the Wayland socket and view snapshot after MCP EOF. The system compositor and its backup were unchanged. The real SDDM/LXQt path remains untested.

## Native Qt Widgets acceptance

- The synthetic Qt 6 client initially failed capture even at 1×: its Wayland trace showed a destination-only viewport with a full SHM buffer. Labwc now verifies and samples that mapping into logical content pixels, while source crops and other unsupported surfaces remain refused.
- The Qt 6 smoke passed on host ASAN/UBSAN and K3 RISC-V using the controlled launcher: image and pointer mapping at 1.25×/90°, stale observation refusal, drag and release, targeted keys, one Unicode edit verified via AT-SPI, and orderly MCP EOF. GTK passed again on the sanitizer build. The K3 Qt development headers were only extracted into a private test tree; no desktop packages or session files were installed.

## Direct deployment-tree acceptance

- The smoke can now use the existing release selector without copying the binaries. It checks that a mismatched release starts no compositor and verifies both direct child executable paths under `/proc` after MCP readiness.
- Host ASAN/UBSAN and K3 RISC-V rehearsals switched to the candidate, passed the full Qt smoke at 1.25×/90°, rolled back, then passed the baseline GTK smoke. Both launches used the expected binary directory and cleaned up after MCP EOF. On K3 the baseline and candidate were different builds, and the system compositor and backup digests were unchanged. This was not a real SDDM/LXQt session switch.

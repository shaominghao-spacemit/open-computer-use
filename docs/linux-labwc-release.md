# Staging and rolling back a labwc/OCU pair

This procedure changes one release selector for **future launches**. It does
not install packages, overwrite system labwc, alter the SDDM configuration,
restart a session, or grant screenshot or input access. Use only verified,
matching builds of the compositor and OCU for the board's architecture.

## Stage both binaries

Under a dedicated, operator-owned root on a local filesystem with trusted
parents, create `releases/RELEASE/` and stage `labwc` and `open-computer-use`
as regular executable files. Do not publish a partially staged release. Use a
new name for each pair, keep both the candidate and the prior known-good pair,
and record the two source revisions and expected SHA-256 digests separately.
Do not modify a staged pair in place. The selector rejects unsafe permissions,
symlink releases or binaries, and digest mismatches. It treats the operator
and anything else with write access as trusted; digests are not signatures.

## Select and verify

From the repository root, run the selector under the account that owns the
release tree. Use `--expect none` only to initialize a new tree. Thereafter use
the exact currently selected release name as `--expect`, so a stale operator
cannot overwrite a newer choice. Supply hashes from the reviewed build record.

```sh
python3 scripts/linux-labwc-select-release.py --root "$RELEASE_ROOT" \
    --expect "$BASELINE" --release "$CANDIDATE" \
    --labwc-sha256 "$CANDIDATE_LABWC_SHA" --ocu-sha256 "$CANDIDATE_OCU_SHA"
python3 scripts/tests/linux-labwc-mcp-smoke.py \
    --launcher scripts/linux-labwc-session.py \
    --release-root "$RELEASE_ROOT" --expect-release "$CANDIDATE" \
    --drag --keyboard --text
```

The smoke checks the executable path of both launcher children via `/proc`.
With `--release-root`, it uses the selected pair directly and does not stage
copies or change the selector. If launching the binaries by hand, resolve
`current` **once**: two independent lookups could straddle a release switch.
The smoke creates a
headless Wayland server, private D-Bus session, and synthetic GTK windows. It
requires `dbus-run-session`, PyGObject/GTK 3, and Pillow. `--text` verifies an
exact Unicode write to a synthetic GTK entry with an AT-SPI read-back and no
additional keyboard events. Pass `--wlr-randr PATH`
to additionally exercise 1.25x scale and 90-degree rotation. Only pass flags
supported by the selected release. A real SDDM/LXQt launch is separate and
requires explicit agreement on the test window, allowed operations, exclusive
board use, and the session restart.

To exercise a native Qt 6 Widgets client instead, build the synthetic fixture
with a C++17 compiler, Qt 6 development headers and the Qt Wayland runtime:

```sh
c++ -std=c++17 -fPIC scripts/tests/linux-labwc-qt-fixture.cpp \
    $(pkg-config --cflags --libs Qt6Widgets) -o "$QT_FIXTURE"
```

Add `--qt-fixture "$QT_FIXTURE"` to the smoke command. The Qt run requires a
labwc build supporting destination-only viewports over a full SHM buffer. It
verifies the same screenshot mapping and native tool actions without starting
LXQt or reading an existing desktop session.

## Start a controlled session

A trusted stdio MCP host can run the launcher in a fresh login context after
selection. Use a session-owned `XDG_RUNTIME_DIR` (mode `0700`), the D-Bus address
for that same session, and a trusted labwc configuration directory. Do not
supply an existing display, snapshot override, or AT-SPI bus override. For
headless development, use the isolated smoke instead of reusing a desktop bus.

```sh
python3 scripts/linux-labwc-session.py --root "$RELEASE_ROOT" \
    --expect-release "$CANDIDATE" --config-dir "$LABWC_CONFIG_DIR" --keyboard
```

The launcher pins the selected version directory, creates separate unnamed
socketpairs, and looks for readiness from the compositor it started. It
requires the Wayland socket's kernel PID and UID to match that process before
launching OCU. MCP uses stdin/stdout; logs go to stderr. Close the host's input
to terminate OCU and then labwc, or signal the launcher for orderly teardown.
`--keyboard` separately opts into targeted `press_key`; omit it for older pairs
without that capability. This is not an SDDM session installer, and it does not
start LXQt unless the trusted compositor configuration does so. No new MCP
listener is created. Retain the baseline pair until the candidate exits.

## Roll back

```sh
python3 scripts/linux-labwc-select-release.py --root "$RELEASE_ROOT" \
    --expect "$CANDIDATE" --release "$BASELINE" \
    --labwc-sha256 "$BASELINE_LABWC_SHA" --ocu-sha256 "$BASELINE_OCU_SHA"
```

Retest the prior pair using `--release-root "$RELEASE_ROOT" --expect-release
"$BASELINE"` and only the smoke flags that pair supports. A switch does not
change a running process. If the selector reports an error, read `current`
before retrying: a filesystem error after the atomic rename can occur after
the selector has changed.

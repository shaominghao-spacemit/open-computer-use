#!/usr/bin/env python3
"""Exercise native OCU tools on a private headless labwc and GTK window."""

import argparse
import base64
import contextlib
import io
import json
import os
from pathlib import Path
import re
import select
import shutil
import socket
import struct
import subprocess
import sys
import tempfile
import time

TITLE = "OCU Labwc Smoke"
TEST_TEXT = "K3 \u4f60\u597d \u00e9 \U0001f680"


def fixture(editable=False):
    import gi
    gi.require_version("Gtk", "3.0")
    gi.require_version("Gdk", "3.0")
    from gi.repository import Gdk, Gtk

    window = Gtk.Window(title=TITLE)
    window.set_decorated(False)
    window.set_resizable(False)
    window.set_default_size(320, 200)
    css = Gtk.CssProvider()
    css.load_from_data(b"window { background-image: linear-gradient(to bottom right, "
                       b"#306090 0%, #306090 40%, #a04020 60%, #a04020 100%); }")
    window.get_style_context().add_provider(css, Gtk.STYLE_PROVIDER_PRIORITY_APPLICATION)
    window.add_events(Gdk.EventMask.BUTTON_PRESS_MASK | Gdk.EventMask.BUTTON_RELEASE_MASK |
                      Gdk.EventMask.POINTER_MOTION_MASK)
    held = False

    def record_button(_, event, kind):
        nonlocal held
        # GTK emits an additional 2BUTTON_PRESS signal for a quick second click.
        if event.type in (Gdk.EventType.BUTTON_PRESS, Gdk.EventType.BUTTON_RELEASE):
            held = event.type == Gdk.EventType.BUTTON_PRESS
            print(f"{kind} {event.button} {int(event.x)} {int(event.y)}", flush=True)
        return True

    def record_motion(_, event):
        if held:
            print(f"held-motion {int(event.x)} {int(event.y)}", flush=True)
        return True

    window.connect("motion-notify-event", record_motion)
    for signal in ("button-press-event", "button-release-event"):
        window.connect(signal, record_button, signal)
    def record_key(_, event, kind):
        mask = Gdk.ModifierType.CONTROL_MASK | Gdk.ModifierType.SHIFT_MASK
        print(f"{kind} {event.keyval} {int(event.state & mask)}", flush=True)
        return True

    for signal in ("key-press-event", "key-release-event"):
        window.connect(signal, record_key, signal)
    window.connect("focus-in-event", lambda *_: print("keyboard-focus", flush=True))
    if editable:
        entry = Gtk.Entry()
        entry.set_name("ocu-smoke-entry")
        entry.connect("changed", lambda widget: print(
            "text-changed " + json.dumps(widget.get_text()), flush=True))
        window.add(entry)
        window.set_focus(entry)
    window.show_all()
    Gtk.main()


def spawn(stack, command, env, *, pass_fds=(), stop_timeout=3, **kwargs):
    proc = subprocess.Popen(command, env=env, pass_fds=pass_fds, **kwargs)

    def stop():
        if proc.poll() is None:
            proc.terminate()
        try:
            proc.wait(timeout=stop_timeout)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait(timeout=3)
        for pipe in (proc.stdin, proc.stdout):
            if pipe is not None:
                pipe.close()

    stack.callback(stop)
    return proc


def fixture_device(path, *, keyboard=False):
    # Inert devices advertise the corresponding seat capabilities in headless mode.
    # This connection never sends motion, button, or key events.
    conn = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    conn.settimeout(3)
    conn.connect(str(path))

    def send(obj, opcode, payload):
        conn.sendall(struct.pack("=II", obj, (8 + len(payload)) << 16 | opcode) + payload)

    def receive(size):
        data = bytearray()
        while len(data) < size:
            chunk = conn.recv(size - len(data))
            if not chunk:
                raise RuntimeError("fixture Wayland socket closed")
            data.extend(chunk)
        return data

    try:
        send(1, 1, struct.pack("=I", 2))  # wl_display.get_registry
        send(1, 0, struct.pack("=I", 3))  # wl_display.sync
        manager = (b"zwp_virtual_keyboard_manager_v1\0" if keyboard
                   else b"zwlr_virtual_pointer_manager_v1\0")
        global_name = seat_name = None
        while True:
            obj, header = struct.unpack("=II", receive(8))
            body = receive((header >> 16) - 8)
            if obj == 2 and header & 0xffff == 0:
                name, size = struct.unpack_from("=II", body)
                if body[8:8 + size] == manager:
                    global_name = name
                elif body[8:8 + size] == b"wl_seat\0":
                    seat_name = name
            if obj == 3:
                break
        if global_name is None or (keyboard and seat_name is None):
            raise RuntimeError("headless compositor did not advertise the fixture device globals")

        def bind(name, interface, obj):
            send(2, 0, struct.pack("=II", name, len(interface))
                 + interface.ljust((len(interface) + 3) & ~3, b"\0") + struct.pack("=II", 1, obj))

        bind(global_name, manager, 4)
        seat, device, barrier = 0, 5, 6
        if keyboard:
            seat, device, barrier = 5, 6, 7
            bind(seat_name, b"wl_seat\0", seat)
        send(4, 0, struct.pack("=II", seat, device))
        send(1, 0, struct.pack("=I", barrier))
        while True:
            obj, header = struct.unpack("=II", receive(8))
            receive((header >> 16) - 8)
            if obj == barrier:
                break
        return conn
    except BaseException:
        conn.close()
        raise


def smoke(args):
    from PIL import Image

    toolkit = "Qt" if args.qt_fixture else "GTK"
    with contextlib.ExitStack() as stack:
        root = Path(stack.enter_context(tempfile.TemporaryDirectory(prefix="ocu-mcp-", dir="/tmp")))
        stack.callback(lambda: print(f"Isolated run finished: {root.name}", flush=True))
        env = {key: value for key, value in os.environ.items() if key in (
            "PATH", "LD_LIBRARY_PATH", "DBUS_SESSION_BUS_ADDRESS", "LSAN_OPTIONS")}
        for key, leaf in (("HOME", "home"), ("XDG_RUNTIME_DIR", "runtime"),
                          ("XDG_CONFIG_HOME", "config"), ("XDG_CONFIG_DIRS", "config-dirs"),
                          ("XDG_DATA_HOME", "data"), ("XDG_CACHE_HOME", "cache")):
            path = root / leaf
            path.mkdir(mode=0o700)
            env[key] = str(path)
        env.update(LANG="C.UTF-8", WLR_BACKENDS="headless", WLR_RENDERER="pixman", WLR_HEADLESS_OUTPUTS="1",
                   LABWC_UPDATE_ACTIVATION_ENV="0", XDG_SESSION_TYPE="wayland", GDK_BACKEND="wayland",
                   OPEN_COMPUTER_USE_ACTION_READ_BACK="0")
        if args.qt_fixture:
            env.update(QT_QPA_PLATFORM="wayland", QT_LINUX_ACCESSIBILITY_ALWAYS_ON="1",
                       QT_WAYLAND_DISABLE_WINDOWDECORATION="1")

        def fixture_cmd(flag):
            return [args.qt_fixture, flag] if args.qt_fixture else [sys.executable, __file__, flag]

        config = root / "labwc"
        config.mkdir()
        (config / "rc.xml").write_text("<labwc_config/>", encoding="utf-8")
        for name in ("autostart", "shutdown", "environment"):
            (config / name).touch()
        if args.keyboard:
            env.update(XKB_DEFAULT_RULES="evdev", XKB_DEFAULT_MODEL="pc105", XKB_DEFAULT_LAYOUT="us",
                       XKB_DEFAULT_VARIANT="", XKB_DEFAULT_OPTIONS="")
        logs = stack.enter_context(open(root / "labwc.log", "w+"))
        runtime = Path(env["XDG_RUNTIME_DIR"])
        mcp = None
        if args.launcher:
            if args.release_root:
                release_root = Path(args.release_root)
                release = args.expect_release
            else:
                release_root, release = root, "fixture"
                pair = release_root / "releases" / release
                pair.mkdir(parents=True)
                shutil.copy(args.labwc, pair / "labwc")
                shutil.copy(args.ocu, pair / "open-computer-use")
                (release_root / "current").symlink_to(f"releases/{release}")
            command = [sys.executable, args.launcher, "--root", str(release_root), "--config-dir", str(config)]
            wrong_release = "other" if release != "other" else "fixture"
            rejected = subprocess.run(command + ["--expect-release", wrong_release], env=env,
                                      capture_output=True, timeout=5)
            assert rejected.returncode == 1 and not rejected.stdout and b"nothing started" in rejected.stderr
            assert not list(runtime.iterdir()), "mismatched release started a compositor"
            command += ["--expect-release", release]
            if args.keyboard:
                command.append("--keyboard")
            server = mcp = spawn(stack, command, env, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                 stderr=logs, stop_timeout=12)
        else:
            sockets = [("capture", *socket.socketpair(socket.AF_UNIX, socket.SOCK_SEQPACKET)),
                       ("click", *socket.socketpair(socket.AF_UNIX, socket.SOCK_SEQPACKET))]
            if args.keyboard:
                sockets.append(("keyboard", *socket.socketpair(socket.AF_UNIX, socket.SOCK_SEQPACKET)))
            labwc_cmd = [args.labwc, "-C", str(config)]
            mcp_cmd = [args.ocu, "mcp"]
            for name, host_sock, labwc_sock in sockets:
                stack.enter_context(host_sock)
                stack.enter_context(labwc_sock)
                labwc_cmd += [f"--computer-use-{name}-fd", str(labwc_sock.fileno())]
                mcp_cmd += [f"--labwc-{name}-fd", str(host_sock.fileno())]
            server = spawn(stack, labwc_cmd, env, pass_fds=tuple(sock.fileno() for _, _, sock in sockets),
                           stdout=logs, stderr=logs)
            for _, _, sock in sockets:
                sock.close()

        def wait_view(client=None):
            deadline = time.monotonic() + 8
            while time.monotonic() < deadline:
                if server.poll() is not None or (client and client.poll() is not None):
                    break
                # The launcher owns the compositor PID; the runtime directory
                # is private to this test and contains one compositor only.
                exports = list((runtime / "labwc").glob("views-*.json")) if args.launcher else [
                    runtime / "labwc" / f"views-{server.pid}.json"]
                if len(exports) == 1 and exports[0].is_file():
                    doc = json.loads(exports[0].read_text(encoding="utf-8"))
                    if client is None or any(v["pid"] == client.pid and v["title"] == TITLE and v["visible"] for v in doc["views"]):
                        return doc
                time.sleep(0.02)
            logs.seek(0)
            raise RuntimeError(f"isolated compositor or window not ready:\n{logs.read()}")

        env["WAYLAND_DISPLAY"] = wait_view()["wayland_display"]
        stack.enter_context(fixture_device(runtime / env["WAYLAND_DISPLAY"]))
        if args.keyboard or args.text:
            stack.enter_context(fixture_device(runtime / env["WAYLAND_DISPLAY"], keyboard=True))
        client = spawn(stack, fixture_cmd("--fixture"), env, stdout=subprocess.PIPE)
        doc = wait_view(client)
        box = next(v["content"] for v in doc["views"] if v["pid"] == client.pid and v["title"] == TITLE)
        if mcp is None:
            mcp = spawn(stack, mcp_cmd, env, pass_fds=tuple(sock.fileno() for _, sock, _ in sockets),
                        stdin=subprocess.PIPE, stdout=subprocess.PIPE)
            for _, sock, _ in sockets:
                sock.close()
        next_id = 0

        def rpc(method, params=None):
            nonlocal next_id
            next_id += 1
            request = {"jsonrpc": "2.0", "id": next_id, "method": method, "params": params or {}}
            mcp.stdin.write(json.dumps(request).encode() + b"\n")
            mcp.stdin.flush()
            if not select.select([mcp.stdout], [], [], 6)[0]:
                raise RuntimeError(f"timed out waiting for {method}")
            line = mcp.stdout.readline()
            if not line:
                raise RuntimeError(f"MCP exited before replying to {method}")
            response = json.loads(line)
            assert response["id"] == next_id, response
            return response["result"]

        def call(name, **params):
            return rpc("tools/call", {"name": name, "arguments": {"app": str(client.pid), **params}})

        def observe():
            deadline = time.monotonic() + 5
            while True:
                result = call("get_app_state", include_ax=False)
                if not result["isError"]:
                    break
                if time.monotonic() >= deadline:
                    raise RuntimeError(result["content"])
                time.sleep(0.04)
            text = result["content"][0]["text"]
            ids = re.findall(r"observation_id=([0-9a-f]{32})(?![0-9a-f])", text)
            assert len(ids) == 1 and TITLE in text, text
            png = next(item["data"] for item in result["content"] if item["type"] == "image")
            with Image.open(io.BytesIO(base64.b64decode(png)), formats=["PNG"]) as image:
                assert image.size == (box["width"], box["height"]), image.size
                with image.convert("RGB") as rgb:
                    assert rgb.getpixel((37, 53)) == (48, 96, 144), "wrong upper-left root pixel"
                    assert rgb.getpixel((263, 131)) == (160, 64, 32), "wrong lower-right root pixel"
            return ids[0]

        def configure_output(scale, transform):
            def query():
                return json.loads(subprocess.check_output([args.wlr_randr, "--json"], env=env, timeout=5))

            outputs = query()
            if len(outputs) != 1 or not outputs[0]["name"].startswith("HEADLESS-"):
                raise RuntimeError("expected exactly one private headless output")
            name = outputs[0]["name"]
            subprocess.run([args.wlr_randr, "--output", name, "--scale", str(scale),
                            "--transform", transform], env=env, check=True, timeout=5)
            updated = query()
            assert len(updated) == 1 and updated[0]["name"] == name, updated
            assert abs(updated[0]["scale"] - scale) < 0.001 and updated[0]["transform"] == transform, updated

        listed = rpc("tools/list")["tools"]
        if args.launcher:
            pair = (release_root / "releases" / release).resolve(strict=True)
            children = Path(f"/proc/{mcp.pid}/task/{mcp.pid}/children").read_text().split()
            executables = {Path(os.readlink(f"/proc/{pid}/exe")) for pid in children}
            assert len(children) == 2 and executables == {pair / "labwc", pair / "open-computer-use"}, executables
            print(f"PASS: both processes execute from selected release {release}", flush=True)
        assert "observation_id" in next(tool for tool in listed if tool["name"] == "click")["inputSchema"]["properties"]
        first = observe()
        assert call("click", x=37, y=53)["isError"], "missing ID dispatched"
        second = observe()
        assert first != second, "observation ID reused"
        assert call("click", x=37, y=53, observation_id=first)["isError"], "superseded ID dispatched"
        assert call("click", x=37, y=53, observation_id=second, click_count=1.5)["isError"], "non-single click dispatched"
        result = call("click", x=37, y=53, observation_id=second)
        assert not result["isError"] and "queued" in result["content"][0]["text"], result
        assert call("click", x=37, y=53, observation_id=second)["isError"], "replay dispatched"
        expired = observe()
        time.sleep(2.1)
        assert call("click", x=37, y=53, observation_id=expired)["isError"], "expired ID dispatched"
        expected = ["button-press-event 1 37 53", "button-release-event 1 37 53"]
        if args.wlr_randr:
            start = time.monotonic()
            before_change = observe()
            configure_output(1.25, "90")
            rejected = call("click", x=263, y=131, observation_id=before_change)
            assert time.monotonic() - start < 2, "layout test exceeded the observation lifetime"
            assert rejected["isError"], "pre-layout ID dispatched"
            after_change = observe()
            result = call("click", x=263, y=131, observation_id=after_change)
            assert not result["isError"] and "queued" in result["content"][0]["text"], result
            expected.extend(("button-press-event 1 263 131", "button-release-event 1 263 131"))
            print("PASS: 1.25x/90-degree output preserved image mapping and rejected the old observation", flush=True)
        if args.drag:
            coords = dict(from_x=37, from_y=53, to_x=263, to_y=131)
            assert "observation_id" in next(tool for tool in listed if tool["name"] == "drag")["inputSchema"]["properties"]
            assert call("drag", **coords)["isError"], "drag without observation dispatched"
            invalid = observe()
            assert call("drag", observation_id=invalid, **{**coords, "to_x": box["width"]})["isError"]
            assert call("drag", observation_id=invalid, **coords)["isError"], "invalid drag did not consume the observation"
            observed = observe()
            result = call("drag", observation_id=observed, **coords)
            assert not result["isError"] and "Targeted drag queued" in result["content"][0]["text"], result
            assert call("drag", observation_id=observed, **coords)["isError"], "drag replay dispatched"
            assert call("click", x=37, y=53, observation_id=observed)["isError"], "drag observation reused for click"
            result = call("click", x=37, y=53, observation_id=observe())
            assert not result["isError"] and "Targeted click queued" in result["content"][0]["text"], result
            expected.extend(("button-press-event 1 37 53", "button-release-event 1 263 131",
                             "button-press-event 1 37 53", "button-release-event 1 37 53"))
        if args.keyboard:
            assert "observation_id" in next(tool for tool in listed if tool["name"] == "press_key")["inputSchema"]["properties"]
            assert call("press_key", key="b")["isError"], "key without an observation dispatched"
            invalid = observe()
            assert call("press_key", key="CapsLock", observation_id=invalid)["isError"]
            assert call("press_key", key="b", observation_id=invalid)["isError"], "invalid key did not consume observation"
            for key in ("Ctrl+a", "Shift+a", "b"):
                observed = observe()
                result = call("press_key", key=key, observation_id=observed)
                assert not result["isError"] and "Targeted key queued" in result["content"][0]["text"], result
                assert call("press_key", key=key, observation_id=observed)["isError"], "key replay dispatched"

            # Opening a second synthetic window changes actual seat focus.
            blocker = spawn(stack, fixture_cmd("--fixture"), env, stdout=subprocess.PIPE)
            wait_view(blocker)
            if not select.select([blocker.stdout], [], [], 3)[0] or blocker.stdout.readline() != b"keyboard-focus\n":
                raise RuntimeError("second synthetic window did not obtain keyboard focus")
            # Give both clients time to finish their focus-change repaints.
            # Otherwise a new surface commit can invalidate the observation first.
            time.sleep(0.25)
            rejected = call("press_key", key="b", observation_id=observe())
            assert rejected["isError"] and "does not hold keyboard focus" in rejected["content"][0]["text"], rejected
            if select.select([blocker.stdout], [], [], 0.2)[0]:
                raise RuntimeError("unexpected event in second synthetic window")
        if args.text:
            editor = spawn(stack, fixture_cmd("--text-fixture"), env, stdout=subprocess.PIPE)
            wait_view(editor)
            if not select.select([editor.stdout], [], [], 3)[0] or editor.stdout.readline() != b"keyboard-focus\n":
                raise RuntimeError("synthetic text window did not obtain keyboard focus")
            target = str(editor.pid)
            before = call("type_text", app=target, text=TEST_TEXT)
            assert before["isError"], "text write without an app snapshot was accepted"
            assert not select.select([editor.stdout], [], [], 0.2)[0], "unexpected event before text write"
            state = call("get_app_state", app=target, include_screenshot=False)
            assert not state["isError"], state
            result = call("type_text", app=target, text=TEST_TEXT)
            assert not result["isError"], result
            if not select.select([editor.stdout], [], [], 3)[0]:
                raise RuntimeError(f"synthetic {toolkit} entry did not change")
            change = editor.stdout.readline().decode("utf-8")
            assert change.startswith("text-changed "), change
            assert json.loads(change.removeprefix("text-changed ")) == TEST_TEXT, change
            state = call("get_app_state", app=target, include_screenshot=False)
            assert not state["isError"] and TEST_TEXT in state["content"][0]["text"], state
            assert not select.select([editor.stdout], [], [], 0.2)[0], "extra text or keyboard event"
            print(f"PASS: Unicode text inserted once and verified by {toolkit} and AT-SPI", flush=True)
        line = call("get_app_state", include_screenshot=False, max_tree_nodes=10)
        assert not line["isError"] and all(item["type"] != "image" for item in line["content"]), line
        events = bytearray()
        deadline = time.monotonic() + 3
        while time.monotonic() < deadline:
            received = events.count(b"button-release-event")
            timeout = min(0.2, deadline - time.monotonic()) if received >= len(expected) // 2 else deadline - time.monotonic()
            if not select.select([client.stdout], [], [], max(0, timeout))[0]:
                break
            chunk = os.read(client.stdout.fileno(), 4096)
            if not chunk:
                break
            events.extend(chunk)
        lines = events.decode().splitlines()
        buttons = [line for line in lines if line.startswith("button-")]
        assert buttons == expected, lines
        if args.keyboard:
            keys = [line for line in lines if line.startswith("key-")]
            expected_keys = [f"key-{kind}-event {sym} {mods}"
                             for sym, mods in ((97, 4), (65, 1), (98, 0)) for kind in ("press", "release")]
            assert keys == expected_keys, lines
            print("PASS: scoped keyboard modifiers and actual focus verified", flush=True)
        if args.drag:
            release = lines.index("button-release-event 1 263 131", 0 if not args.wlr_randr else lines.index("button-release-event 1 263 131") + 1)
            start = max(i for i in range(release) if lines[i] == "button-press-event 1 37 53")
            held = lines[start + 1:release]
            assert held and held[-1] == "held-motion 263 131", held
            assert all(line.startswith("held-motion ") for line in held), held
            print("PASS: same-window drag motion arrived before release and the next click succeeded", flush=True)
        print(f"PASS: {toolkit} received exactly the expected MCP button events", flush=True)
        if args.launcher:
            mcp.stdin.close()
            code = mcp.wait(timeout=12)
            logs.seek(0)
            assert code == 0, logs.read()
            assert not (runtime / env["WAYLAND_DISPLAY"]).exists(), "Wayland socket remained after MCP EOF"
            assert not list((runtime / "labwc").glob("views-*.json")), "view snapshot remained after MCP EOF"
            print("PASS: selected pair launched and both processes stopped on MCP EOF", flush=True)


if __name__ == "__main__":
    if sys.argv[1:] in (["--fixture"], ["--text-fixture"]):
        fixture(editable=sys.argv[1] == "--text-fixture")
    else:
        parser = argparse.ArgumentParser(description=__doc__)
        parser.add_argument("--labwc", type=lambda arg: str(Path(arg).resolve(strict=True)))
        parser.add_argument("--ocu", type=lambda arg: str(Path(arg).resolve(strict=True)))
        parser.add_argument("--release-root", type=lambda arg: str(Path(arg).absolute()),
                            help="use the selected pair in this existing deployment tree without changing it")
        parser.add_argument("--expect-release", help="required name of the selected deployment release")
        parser.add_argument("--wlr-randr", type=lambda arg: str(Path(arg).resolve(strict=True)),
                            help="also verify a 1.25x, 90-degree headless output")
        parser.add_argument("--drag", action="store_true", help="also verify observation-bound drag delivery")
        parser.add_argument("--keyboard", action="store_true", help="also verify focused keyboard delivery")
        parser.add_argument("--text", action="store_true", help="also verify AT-SPI Unicode text insertion")
        parser.add_argument("--launcher", type=lambda arg: str(Path(arg).resolve(strict=True)),
                            help="stage the pair and exercise the trusted stdio launcher")
        parser.add_argument("--qt-fixture", type=lambda arg: str(Path(arg).resolve(strict=True)),
                            help="use the built synthetic Qt Widgets client instead of GTK")
        parser.add_argument("--private-bus", action="store_true", help=argparse.SUPPRESS)
        args = parser.parse_args()
        if args.release_root:
            if not args.launcher or not args.expect_release or args.labwc or args.ocu:
                parser.error("--release-root needs --launcher and --expect-release instead of --labwc and --ocu")
        elif args.expect_release or not (args.labwc and args.ocu):
            parser.error("supply --labwc and --ocu, or use --release-root with --expect-release")
        if not args.private_bus:
            clean = {k: v for k, v in os.environ.items() if k in ("PATH", "LD_LIBRARY_PATH", "LSAN_OPTIONS")}
            os.execvpe("dbus-run-session", ["dbus-run-session", "--", sys.executable,
                                          __file__, *sys.argv[1:], "--private-bus"], clean)
        smoke(args)

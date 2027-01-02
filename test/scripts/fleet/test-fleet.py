#!/usr/bin/env python3
"""End-to-end checks for running Olla as a gateway over a small fleet.

Boots mock llama-swap backends and a given Olla binary on free ports, then checks
capacity spill, conversation stickiness, failover, swap avoidance, model choice and
draining.
Scenarios are independent and run in parallel. Python 3 standard library only.

Usage: test-fleet.py /path/to/olla [--mock /path/to/ollamock] [--only NAME] [--keep-logs]
"""

import argparse
import contextlib
import datetime
import gzip
import http.client
import http.server
import itertools
import json
import os
import pathlib
import re
import select
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import threading
import time
from concurrent.futures import ThreadPoolExecutor

REPO = pathlib.Path(__file__).resolve().parents[3]
OPENAI = "/olla/proxy/v1/chat/completions"
ANTHROPIC = "/olla/anthropic/v1/messages"
# TEST-NET-1 is never routed, so a connection attempt normally gets no answer.
BLACK_HOLES = ("192.0.2.1", "10.255.255.1")
LONG_SYSTEM = "You are a careful assistant for a shared deployment. " * 100

# Below the ports that systems hand out by themselves, or an outgoing connection could take
# one while the process that owns it is restarting.
PORTS = range(20000, 32000)
PORTS_PER_RUN = 500


def run_ports():
    """Yields the ports of this run. It listens on the first of its block to the end, which
    keeps other runs away from the rest."""
    for first in PORTS[::PORTS_PER_RUN]:
        with socket.socket() as claim:
            try:
                claim.bind(("127.0.0.1", first))
                claim.listen()
            except OSError:
                continue
            for port in range(first + 1, first + PORTS_PER_RUN):
                with socket.socket() as s:
                    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)  # as servers do
                    try:
                        s.bind(("127.0.0.1", port))
                    except OSError:
                        continue
                yield port
            raise RuntimeError(f"a run needs more than {PORTS_PER_RUN} ports")
    raise RuntimeError(f"no block of ports is free between {PORTS.start} and {PORTS.stop}")


_port_lock = threading.Lock()
_ports = run_ports()


def free_port():
    with _port_lock:
        return next(_ports)


def bearer(key):
    return {"Authorization": f"Bearer {key}"} if key else {}


def get_json(port, path, timeout=5, headers=None):
    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=timeout)
    try:
        conn.request("GET", path, headers=headers or {})
        resp = conn.getresponse()
        return resp.status, json.loads(resp.read())
    finally:
        conn.close()


def wait_for(cond, timeout, what, seen=None):
    """Polls until cond() is true and returns how long that took. seen() tells what there is instead."""
    start = time.monotonic()
    while time.monotonic() - start < timeout:
        with contextlib.suppress(OSError, ValueError, KeyError, http.client.HTTPException):
            if cond():
                return time.monotonic() - start
        time.sleep(0.05)
    raise TimeoutError(f"timed out after {timeout}s waiting for {what}" + (f", there is {seen()}" if seen else ""))


class Reply:
    def __init__(self, conn, resp, stream):
        self.conn, self.resp, self.status = conn, resp, resp.status
        self.endpoint = resp.getheader("X-Olla-Endpoint")
        self.sticky = resp.getheader("X-Olla-Sticky-Session")
        self.model = resp.getheader("X-Olla-Model")
        self.degraded = resp.getheader("X-Olla-Degraded")
        self.rank = resp.getheader("X-Olla-Rank")
        self.headers = resp.headers
        self.body = b"" if stream else resp.read()
        if not stream:
            # Olla gives the place back just after the last byte. It answers a second request
            # on the connection only after that, so the next check finds the place free.
            with contextlib.suppress(OSError, http.client.HTTPException):
                conn.request("GET", "/internal/health")
                conn.getresponse().read()
            conn.close()

    def drain(self):
        self.body = self.resp.read()
        self.conn.close()
        return self.body

    def close(self):
        # The response holds its own reference to the socket, so close both.
        self.resp.close()
        self.conn.close()


class Mock:
    def __init__(self, fleet, name, models, loaded="", load_ms=0, tps=1, chunks=60, port=None):
        self.fleet, self.name, self.port = fleet, name, port or free_port()
        self.args = [
            fleet.mock_bin, "--addr", f"127.0.0.1:{self.port}", "--name", name, "--llama-swap",
            "--models", ",".join(models), "--loaded", loaded, "--load-delay-ms", str(load_ms),
            "--tps", str(tps), "--stream-chunks", str(chunks),
        ]
        self.start()

    def start(self):
        self.proc = self.fleet.spawn(self.args, self.name)
        wait_for(lambda: get_json(self.port, "/health")[0] == 200, 10, self.name)

    def stop(self, wait=True):
        self.proc.send_signal(signal.SIGTERM)
        if wait:
            self.proc.wait(40)

    control = "/_mock/swap"

    def set(self, settle=True, **state):
        """settle waits for Olla's next look at it."""
        self.post(self.control, state, settle)

    def post(self, path, state, settle=True):
        conn = http.client.HTTPConnection("127.0.0.1", self.port, timeout=5)
        conn.request("POST", path, json.dumps(state))
        assert conn.getresponse().status == 200, state
        conn.close()
        if settle:
            time.sleep(2.5)

    def stats(self):
        return get_json(self.port, "/_mock/stats")[1]["llama_swap"]

    def last_request(self):
        return get_json(self.port, "/_mock/last-request")[1]


class Saguaro(Mock):
    """A mock Saguaro. The first model is the real one, the others are aliases of it."""

    def __init__(self, fleet, name, models, slots=2, tps=1, chunks=60):
        self.fleet, self.name, self.port = fleet, name, free_port()
        self.args = [fleet.mock_bin, "--addr", f"127.0.0.1:{self.port}", "--name", name, "--saguaro", str(slots),
                     "--models", ",".join(models), "--tps", str(tps), "--stream-chunks", str(chunks)]
        self.start()

    control = "/_mock/saguaro"

    def stats(self):
        return get_json(self.port, "/_mock/stats")[1]["saguaro"]


class Fleet:
    """One Olla and its backends, owned by one scenario."""

    def __init__(self, opts, name, report):
        self.olla_bin, self.mock_bin, self.old_peer = opts.olla, opts.mock, opts.old_peer
        self.dir = pathlib.Path(opts.workdir) / name
        self.dir.mkdir()
        self.procs, self.logs, self.open = [], [], []
        self.check = lambda label, ok, detail="": report(name, label, ok, detail)

    def sibling(self, name):
        """A second Olla in the same scenario, stopped together with this one."""
        other = Fleet.__new__(Fleet)
        other.olla_bin, other.mock_bin, other.check = self.olla_bin, self.mock_bin, self.check
        other.old_peer = self.old_peer
        other.dir = self.dir / name
        other.dir.mkdir()
        other.procs, other.logs, other.open = self.procs, self.logs, self.open
        return other

    def spawn(self, args, name, env=None):
        log = open(self.dir / f"{name}.log", "ab")
        self.logs.append(log)
        # Its history belongs beside the config, wherever this script is run from.
        env = {**{k: v for k, v in os.environ.items() if k != "STATE_DIRECTORY"}, **(env or {})}
        proc = subprocess.Popen(args, cwd=REPO, stdout=log, stderr=subprocess.STDOUT, env=env)
        self.procs.append(proc)
        return proc

    def start_olla(self, endpoints, proxy=None, key=None, port=None, wait=True, server=None, listing="1m", **extra):
        """key is that of a client who may use every endpoint, when clients are configured.
        listing is how often the models of each endpoint are read.

        Most scenarios are about one thing, so what is on by default is off here until they ask
        for it. Scenario defaults is about a config that leaves it all out."""
        self.port = port or free_port()
        config = {
            "server": {
                "host": "127.0.0.1", "port": self.port,
                "rate_limits": {"global_requests_per_minute": 0, "per_ip_requests_per_minute": 0},
                **(server or {}),
            },
            "proxy": {
                "engine": "olla", "load_balancer": "priority", "priority_busy_threshold": 0,
                "connection_timeout": "2s", "response_header_timeout": "60s",
                "sticky_sessions": {
                    "enabled": True, "idle_ttl_seconds": 14400, "max_sessions": 100000,
                    "key_sources": ["session_header", "conversation"],
                },
                "queue": {"enabled": False}, "context_fit": {"enabled": False},
                "model_affinity": {"hot_overflow": 2, "swap_protect": "10m"},
                **(proxy or {}),
            },
            "translators": {"anthropic": {"enabled": True, "passthrough_enabled": False}},
            "discovery": {
                "type": "static", "health_tick_interval": "1s",
                "model_discovery": {"enabled": True, "interval": listing},
                "static": {"endpoints": endpoints},
            },
            "logging": {"level": "debug", "format": "json"},
            **extra,
        }
        config["proxy"]["model_affinity"] = {"load_empty_at_percent": 0, **config["proxy"]["model_affinity"]}
        config["quality"] = {"downgrade_after": "0s", **config.get("quality", {})}
        self.start_with(config, endpoints, key, wait)

    def start_with(self, config, endpoints, key=None, wait=True):
        """Starts Olla with config as it is, and waits for its endpoints."""
        self.port = config["server"]["port"]
        path = self.dir / "olla.yaml"
        path.write_text(json.dumps(config, indent=2))  # JSON is valid YAML
        self.proc = self.spawn([self.olla_bin, "-c", str(path)], "olla")
        if not wait:
            return
        names = {e["name"] for e in endpoints}
        wait_for(lambda: self.healthy() >= names, 20, "all endpoints healthy in olla")
        models = {m for e in endpoints for m in e.pop("_models", [])}

        def listed():
            data = get_json(self.port, "/olla/proxy/v1/models", headers=bearer(key))[1]["data"]
            return {m["id"] for m in data} >= models

        wait_for(listed, 20, "model discovery")
        time.sleep(1.5)  # let the first loaded-model poll land

    def change(self, edit):
        """Edits the config of the running Olla, replacing the file at once."""
        path = self.dir / "olla.yaml"
        config = json.loads(path.read_text())
        edit(config)
        for e in config["discovery"]["static"]["endpoints"]:
            e.pop("_models", None)
        new = path.with_suffix(".new")
        new.write_text(json.dumps(config, indent=2))
        new.replace(path)

    def config_status(self):
        return get_json(self.port, "/internal/status/endpoints")[1]["config"]

    def healthy(self):
        data = get_json(self.port, "/internal/status/endpoints")[1]
        return {e["name"] for e in data["endpoints"] if e["status"] == "healthy"}

    def send(self, messages, model="m", stream=False, path=OPENAI, headers=None, timeout=30, **extra):
        body = {"model": model, "messages": messages, "stream": stream, **extra}
        if path == ANTHROPIC:
            body.setdefault("max_tokens", 64)
        conn = http.client.HTTPConnection("127.0.0.1", self.port, timeout=timeout)
        conn.request("POST", path, json.dumps(body), {"Content-Type": "application/json", **(headers or {})})
        reply = Reply(conn, conn.getresponse(), stream)
        if stream:
            self.open.append(reply)
        return reply

    def close_streams(self):
        # Only those of now: closing them lets waiting requests begin, whose streams are added
        # to the same list meanwhile.
        count = len(self.open)
        for r in self.open[:count]:
            r.close()
        del self.open[:count]

    def shutdown(self):
        self.close_streams()
        for p in self.procs:
            if p.poll() is None:
                p.kill()
        for p in self.procs:
            p.wait(10)
        for log in self.logs:
            log.close()


def endpoint(mock, priority, max_active, models, **extra):
    return {
        "name": mock.name, "url": f"http://127.0.0.1:{mock.port}", "type": "openai-compatible",
        "priority": priority, "max_active": max_active, "model_url": "/v1/models",
        "health_check_url": "/health", "loaded_models_url": "/running",
        "check_interval": "2s", "check_timeout": "1s", "_models": models, **extra,
    }


def saguaro_endpoint(mock, priority, max_active, models, **extra):
    # A host of a class says when it gets new chats by its class, not by a number, so it has no
    # priority in the config at all: one with both is an error at the start.
    e = {"name": mock.name, "url": f"http://127.0.0.1:{mock.port}", "type": "saguaro", "priority": priority,
         "max_active": max_active, "check_interval": "2s", "check_timeout": "1s", "_models": models, **extra}
    if priority is None:
        del e["priority"]
    return e


def trio(fleet, models=("m",), loaded="m", load_ms=0, caps=(8, 2, 2), priorities=(100, 90, 80), **kw):
    mocks = [Mock(fleet, n, models, loaded, load_ms, **kw) for n in "abc"]
    fleet.start_olla([endpoint(m, p, c, list(models)) for m, p, c in zip(mocks, priorities, caps)])
    return mocks


def total_swaps(*mocks):
    return sum(m.stats()["swaps"] for m in mocks)


def user(text):
    return {"role": "user", "content": text}


class Chat:
    """A client that resends its whole history, as real chat clients do."""

    def __init__(self, fleet, opening, model="m", style="openai"):
        self.fleet, self.model, self.style = fleet, model, style
        self.opening, self.turn, self.history = opening, 0, []

    def _next_messages(self):
        n = self.turn
        if self.style == "openai-tools" and n > 1:
            return [{"role": "tool", "tool_call_id": f"call_{n - 1}", "content": f"result {n}"}]
        if self.style == "anthropic-tools" and n > 1:
            return [{"role": "user", "content": [
                {"type": "tool_result", "tool_use_id": f"call_{n - 1}", "content": f"result {n}"}]}]
        if self.style.startswith("anthropic"):
            return [{"role": "user", "content": [{"type": "text", "text": f"{self.opening} {n}"}]}]
        return [user(f"{self.opening} {n}")]

    def _assistant(self):
        n = self.turn
        if self.style == "openai-tools":
            return {"role": "assistant", "content": None, "tool_calls": [{
                "id": f"call_{n}", "type": "function",
                "function": {"name": "lookup", "arguments": json.dumps({"n": n})}}]}
        if self.style == "anthropic-tools":
            return {"role": "assistant", "content": [
                {"type": "tool_use", "id": f"call_{n}", "name": "lookup", "input": {"n": n}}]}
        if self.style == "anthropic":
            return {"role": "assistant", "content": [
                {"type": "thinking", "thinking": f"hmm {n}", "signature": "x"},
                {"type": "text", "text": f"answer {n}"}]}
        return {"role": "assistant", "content": f"answer {n}"}

    def say(self, **kw):
        self.turn += 1
        self.history += self._next_messages()
        # The system prompt changes every turn, as prompts carrying a clock do.
        system = f"{LONG_SYSTEM} Turn time: {self.turn}"
        if self.style.startswith("anthropic"):
            # Clients move the cache breakpoint to the newest message each turn.
            messages = json.loads(json.dumps(self.history))
            messages[-1]["content"][-1]["cache_control"] = {"type": "ephemeral"}
            reply = self.fleet.send(messages, self.model, path=ANTHROPIC, system=system, **kw)
        else:
            messages = [{"role": "system", "content": system}, *self.history]
            reply = self.fleet.send(messages, self.model, **kw)
        self.history.append(self._assistant())
        return reply


def run_turns(chat, count):
    """Returns (endpoints, sticky outcomes, statuses) for the next count turns."""
    replies = [chat.say() for _ in range(count)]
    return [r.endpoint for r in replies], [r.sticky for r in replies], [r.status for r in replies]


# ── Scenarios ────────────────────────────────────────────────────────────────


def scenario_capacity(f):
    trio(f)
    got = [f.send([user(f"chat {i}")], stream=True) for i in range(12)]
    order = "".join(str(r.endpoint) for r in got)
    f.check("fills a to 8, then b to 2, then c to 2", order == "aaaaaaaabbcc", order)
    more = [f.send([user(f"extra {i}")], stream=True) for i in range(9)]
    # The model is loaded everywhere, so each host takes hot_overflow (2) more in priority
    # order. Only then does everything else land on the top host.
    order = "".join(str(r.endpoint) for r in more)
    f.check("overflow uses hot_overflow, then returns to the top host", order == "aabbccaaa", order)
    bad = [r.status for r in got + more if r.status != 200]
    f.check("nothing is rejected when full", not bad, bad)


def scenario_shared_prompt(f):
    trio(f)
    system = {"role": "system", "content": LONG_SYSTEM}
    got = [f.send([system, user(f"question {i}")], stream=True).endpoint for i in range(12)]
    counts = {n: got.count(n) for n in "abc"}
    f.check("new chats sharing a long system prompt spread", counts == {"a": 8, "b": 2, "c": 2}, counts)


def scenario_sticky(f):
    trio(f)
    fill = [f.send([user(f"fill {i}")], stream=True) for i in range(8)]
    chats = {s: Chat(f, f"{s} chat", style=s) for s in ("openai", "openai-tools", "anthropic", "anthropic-tools")}
    first = {s: c.say().endpoint for s, c in chats.items()}
    f.check("chats start on b while a is full", set(first.values()) == {"b"}, first)
    fill += [f.send([user(f"fill b {i}")], stream=True) for i in range(2)]
    f.check("b is now full too", [r.endpoint for r in fill[8:]] == ["b", "b"], [r.endpoint for r in fill[8:]])
    for style, chat in chats.items():
        hosts, sticky, status = run_turns(chat, 9)
        f.check(f"{style}: 9 more turns stay on b above its cap",
                set(hosts) == {"b"} and set(sticky) == {"hit"} and set(status) == {200},
                f"hosts={hosts} sticky={sticky} status={set(status)}")
    f.close_streams()
    hosts, sticky, _ = run_turns(chats["openai"], 2)
    f.check("stays on b once a is free again", set(hosts) == {"b"}, f"{hosts} {sticky}")


def failing(message="non-finite logits"):
    """The fault injection of a Saguaro: every request gets this error instead of an answer."""
    return {"fail": {"status": 503, "error": {"message": message, "type": "server_error"}}}


def scenario_failing_host(f):
    """A host that answers a chat with a 5xx is left by that chat, while other chats still use
    it. A linked gateway is not left out as a whole for a failure of one of its hosts: it applies
    the same rule to them itself."""
    a, b = Saguaro(f, "a", ["m"], slots=4), Saguaro(f, "b", ["m"], slots=4)
    f.start_olla([saguaro_endpoint(a, 100, 4, ["m"]), saguaro_endpoint(b, 90, 4, ["m"])])

    chat = Chat(f, "chat with a host that fails it")
    hosts, _, statuses = run_turns(chat, 2)
    f.check("the chat is at home on a", (set(hosts), set(statuses)) == ({"a"}, {200}), f"{hosts} {statuses}")

    a.set(**failing())
    r = chat.say()
    f.check("the host answers the chat with a 5xx of its own", (r.status, r.endpoint) == (503, "a"), (r.status, r.endpoint))

    hosts, sticky, statuses = run_turns(chat, 3)
    f.check("the chat leaves it for b and stays there",
            (hosts, set(statuses)) == (["b", "b", "b"], {200}) and set(sticky) == {"repin", "hit"},
            f"{hosts} {sticky} {statuses}")

    # Other chats are not kept off a: only the chat that was failed leaves it.
    for i in range(3):
        other = Chat(f, f"chat {i} that a also fails")
        replies = [other.say() for _ in range(2)]
        got = [(r.status, r.endpoint) for r in replies]
        f.check("another chat is failed by a and moves on too", got == [(503, "a"), (200, "b")],
                f"{[(r.status, r.endpoint, r.sticky) for r in replies]}")

    # Rule 5: three different chats failed on one host within five minutes are said once, with
    # what the answer said.
    logged = [json.loads(line) for line in (f.dir / "olla.log").read_text().splitlines()
              if line.startswith("{") and "multiple chats failed on host" in line]
    f.check("three chats that a failed are said once in the log", len(logged) == 1, logged or "nothing")
    if logged:
        f.check("the log names the host and what it answered",
                (logged[0].get("endpoint"), logged[0].get("endpoint_url"), logged[0].get("distinct_chats"),
                 logged[0].get("error")) == ("a", f"http://127.0.0.1:{a.port}", 3, "non-finite logits"), logged[0])

    a.set(fail=None)
    hosts, _, statuses = run_turns(Chat(f, "a chat of its own"), 6)
    f.check("a chat of its own is served by a again", "a" in hosts and set(statuses) == {200}, f"{hosts} {statuses}")
    f.check("a was never taken out of rotation", "a" in f.healthy(), f.healthy())

    # A gateway of its own is not left out as a whole for one of its hosts.
    g = f.sibling("paired")
    yfar, yspare = Saguaro(g, "yfar", ["far"], slots=4), Saguaro(g, "yspare", ["far"], slots=4)
    home = Mock(g, "home", ["m"], "m")
    y = pair(g, [endpoint(home, 100, 4, ["m"])],
             [saguaro_endpoint(yfar, 100, 4, ["far"]), saguaro_endpoint(yspare, 90, 4, ["far"])])
    wait_for(lambda: "far" in listed(g), 20, "the models of the gateway over there")

    over = Chat(g, "chat through a gateway", "far")
    hosts, _, statuses = run_turns(over, 2)
    f.check("the chat goes through the gateway", (set(hosts), set(statuses)) == ({"peer"}, {200}), f"{hosts} {statuses}")

    yfar.set(**failing("the far host has non-finite logits"))
    r = over.say()
    f.check("the failure comes back through the gateway as it is", (r.status, r.endpoint) == (503, "peer"),
            (r.status, r.endpoint))
    r = over.say()
    f.check("the gateway answers it from another of its own hosts, and this side is still there",
            (r.status, r.endpoint) == (200, "peer"), (r.status, r.endpoint))
    hosts, _, statuses = run_turns(over, 2)
    f.check("and goes on through it", (set(hosts), set(statuses)) == ({"peer"}, {200}), f"{hosts} {statuses}")
    f.close_streams()


def scenario_failover(f):
    a, _, c = trio(f)
    c.stop()
    took = wait_for(lambda: "c" not in f.healthy(), 45, "idle host to be marked offline")
    f.check("idle host leaves rotation within 5s", took <= 5, f"{took:.1f}s")

    chat = Chat(f, "failover chat")
    hosts, _, _ = run_turns(chat, 2)
    f.check("chat starts on a", set(hosts) == {"a"}, hosts)
    a.stop()
    r = chat.say()
    f.check("next turn moves without an error", (r.status, r.endpoint) == (200, "b"), f"{r.status} {r.endpoint}")
    hosts, sticky, _ = run_turns(chat, 2)
    f.check("chat stays on its new host", set(hosts) == {"b"} and set(sticky) == {"hit"}, f"{hosts} {sticky}")
    a.args[a.args.index("--loaded") + 1] = ""  # a real host comes back with nothing loaded
    a.start()
    took = wait_for(lambda: "a" in f.healthy(), 90, "restarted host to rejoin")
    f.check("restarted host rejoins within 10s", took <= 10, f"{took:.1f}s")
    hosts, sticky, _ = run_turns(chat, 2)
    f.check("chat does not jump back", set(hosts) == {"b"} and set(sticky) == {"hit"}, f"{hosts} {sticky}")
    # The restarted host has nothing loaded, so b (model loaded) is filled to its cap of 2
    # first. The next chat must then load on a rather than overfill b.
    got = [f.send([user(f"new chat {i}")], stream=True) for i in range(3)]
    order = "".join(str(r.endpoint) for r in got)
    f.check("new chats fill the loaded host, then use the returned one", order == "bba", order)


def scenario_brief_outage(f):
    """The port of a host is closed for a moment, as when a tunnel reconnects. Its chats go
    elsewhere and come back, because the host still has them."""
    a, b = Mock(f, "a", ["m"], "m"), Mock(f, "b", ["m"], "m")
    tunnel = Tunnel(a.port)
    behind = endpoint(a, 100, 8, ["m"], offline_after=3)
    behind["url"] = f"http://127.0.0.1:{tunnel.port}"
    f.start_olla([behind, endpoint(b, 90, 8, ["m"])])
    chat = Chat(f, "chat")
    say = {
        "by its history": chat.say,
        "by its session ID": lambda: f.send([user("same")], headers={"X-Olla-Session-ID": "one"}),
    }
    turn = lambda: {name: (r.status, r.endpoint) for name, r in ((name, send()) for name, send in say.items())}
    f.check("chats start on a", set(turn().values()) == {(200, "a")})
    for name, seconds, then in (("for a moment", 0, "a"), ("for longer", 10, "b")):
        tunnel.cut()
        got = turn()
        f.check(f"port closed {name}: b answers meanwhile", set(got.values()) == {(200, "b")}, got)
        time.sleep(seconds)
        tunnel.restore()
        wait_for(lambda: "a" in f.healthy(), 20, "a to be back")
        time.sleep(2.5)  # it says what it has loaded
        got = turn()
        f.check(f"port closed {name}: they go on at {then}", set(got.values()) == {(200, then)}, got)
    f.check("the host was never restarted", a.stats()["loads"] == 0, a.stats())


def black_hole():
    for host in BLACK_HOLES:
        with socket.socket() as s:
            s.settimeout(1.5)
            try:
                s.connect((host, 9))
            except TimeoutError:
                return host
            except OSError:
                continue
    return None


def scenario_dial_timeout(f):
    host = black_hole()
    if host is None:
        f.check("dial timeout fails over", None, "this network answers for unroutable addresses")
        return
    # Probes go to a live mock, so the host looks healthy but its traffic port is silent.
    front, b = Mock(f, "silent", ["m"], "m"), Mock(f, "b", ["m"], "m")
    base = f"http://127.0.0.1:{front.port}"
    silent = endpoint(front, 100, 8, ["m"])
    silent.update(url=f"http://{host}:9", health_check_url=f"{base}/health",
                  model_url=f"{base}/v1/models", loaded_models_url=f"{base}/running")
    f.start_olla([silent, endpoint(b, 90, 8, ["m"])])
    start = time.monotonic()
    r = f.send([user("hello")])
    took = time.monotonic() - start
    f.check("dial timeout fails over", (r.status, r.endpoint) == (200, "b"), f"{r.status} {r.endpoint} {took:.1f}s")
    f.check("failover takes about connection_timeout", 1.5 <= took <= 5, f"{took:.1f}s")


def scenario_start(f):
    """Hosts that are away or do not answer keep nobody waiting for the others at the start."""
    a, late = Mock(f, "a", ["m"], "m"), Mock(f, "late", ["only-late"], "only-late")
    late.stop()
    with socket.create_server(("127.0.0.1", 0)) as mute:  # takes connections and says nothing
        silent = Mock.__new__(Mock)
        silent.name, silent.port = "silent", mute.getsockname()[1]
        endpoints = [endpoint(a, 100, 2, ["m"]), endpoint(late, 90, 2, ["only-late"]), endpoint(silent, 80, 2, ["silent"], check_timeout="6s", check_interval="7s")]
        for e in endpoints:
            e.pop("_models", None)
        began = time.monotonic()
        f.start_olla(endpoints, wait=False)
        wait_for(lambda: f.healthy() >= {"a"}, 10, "the gateway to listen")
        took = time.monotonic() - began
        r = f.send([user("hello")])
        f.check("the host that is well is used at once", host_and_status(r) == ("a", 200) and took < 4, (took, host_and_status(r)))
        r = f.send([user("hello")], model="silent")
        f.check("a model that the silent one may have is no unknown one", (r.status, bool(r.headers.get("Retry-After"))) == (503, True), r.status)
        early = Later(f, [user("early")], model="only-late")
        late.start()
        got = early.result(10)
        f.check("one that asks for a model of the late one is served or told to come back", got in [("late", 200), (None, 503)], got)
        took = wait_for(lambda: f.send([user("again")], model="only-late").status == 200, 20, "the late one to be used")
        f.check("the late one is used soon after it is up", took < 15, took)


def scenario_swaps(f):
    mocks = trio(f, models=("m1", "m2"), loaded="", load_ms=300)
    one, two = Chat(f, "first", "m1"), Chat(f, "second", "m2")
    seen = {"m1": set(), "m2": set()}
    for _ in range(10):
        for chat in (one, two):
            seen[chat.model].add(chat.say().endpoint)
    stats = {m.name: m.stats() for m in mocks}
    f.check("interleaved chats settle on separate hosts",
            all(len(s) == 1 for s in seen.values()) and seen["m1"] != seen["m2"], seen)
    f.check("no swaps after the first loads",
            sum(s["swaps"] for s in stats.values()) == 0 and sum(s["loads"] for s in stats.values()) == 2, stats)
    r = f.send([user("another m2 chat")], "m2")
    f.check("a new chat goes where its model is loaded", {r.endpoint} == seen["m2"], r.endpoint)


def scenario_burst(f):
    # Equal priorities, so only knowledge of the pending load keeps the burst together.
    mocks = trio(f, models=("m1", "m2"), loaded="", load_ms=1000, caps=(8, 8, 8), priorities=(100, 100, 100))
    with ThreadPoolExecutor(6) as pool:
        got = list(pool.map(lambda i: f.send([user(f"burst {i}")], "m1"), range(6)))
    loads = {m.name: m.stats()["loads"] for m in mocks}
    f.check("a burst for an unloaded model loads it once", sum(loads.values()) == 1, loads)
    f.check("the whole burst succeeds", all(r.status == 200 for r in got), [r.status for r in got])


def scenario_or_better(f):
    """A name gets its model loaded, and a better one only answers while that is not possible. Nothing is set for it."""
    a, b = Mock(f, "a", ["big", "small"], "big"), Mock(f, "b", ["big"], "big")
    plain, exact = "alice-key-0123456789", "bob-key-0123456789"
    clients = [{"name": "alice", "key": plain, "hosts": "all"}, {"name": "bob", "key": exact, "hosts": "all", "or_better": False}]
    f.start_olla([endpoint(a, 100, 2, ["big", "small"]), endpoint(b, 90, 2, ["big"])], key=plain, clients=clients, proxy={"queue": QUEUE},
                 model_ranking_file=ranking_file(f, "ranking: [big, small]\n"))

    def ask(model="small", key=plain, **extra):
        r = f.send([user("hello")], model, headers=bearer(key), **extra)
        return r.status, r.endpoint, r.model

    def holds(mock, model):
        wait_for(lambda: mock.stats()["loaded"] == model, 10, f"{mock.name} to have {model}")
        time.sleep(2.5)  # the gateway looks every 2 seconds, and until then it may expect an earlier load

    f.check("an idle host with a better model loads the one that is named", ask() == (200, "a", "small"), ask())
    f.check("and a better one is left alone where it is", b.stats()["swaps"] == 0, b.stats())
    holds(a, "small")
    b.stop()
    wait_for(lambda: "b" not in f.healthy(), 15, "b to be off")
    ask("big", stream=True)
    holds(a, "big")
    began = time.monotonic()
    f.check("while that is in use it answers itself, at once", ask() == (200, "a", "big") and time.monotonic() - began < 2, time.monotonic() - began)
    with ThreadPoolExecutor(1) as pool:
        waits = pool.submit(ask, key=exact)
        time.sleep(3)
        f.check("one that wants nothing else waits", not waits.done())
        f.close_streams()
        f.check("and gets it", waits.result(20) == (200, "a", "small"), waits.result())

    holds(a, "small")
    ask("big", stream=True)
    holds(a, "big")
    got = [ask()]
    time.sleep(31)
    got.append(ask())
    f.check("somebody who always uses the better one cannot keep the other away", got == [(200, "a", "big"), (200, "a", "small")], got)
    f.close_streams()

    b = Mock(f, "b", ["big"], "big", port=b.port)
    wait_for(lambda: "b" in f.healthy(), 30, "b to be back")
    a.stop()
    wait_for(lambda: "a" not in f.healthy(), 15, "a to be off")
    f.check("with its host off, a better one that is loaded answers", ask() == (200, "b", "big"), ask())
    b.stop()
    wait_for(lambda: "b" not in f.healthy(), 15, "b to be off")
    Mock(f, "b", ["big"], port=b.port)
    wait_for(lambda: "b" in f.healthy(), 30, "b to be back with nothing loaded")
    time.sleep(1.5)
    began, got = time.monotonic(), ask()
    f.check("and if none is, the client hears it at once", got[0] == 503 and time.monotonic() - began < 2, got)


def scenario_default_model(f):
    # A group any member of which may answer; "Main" is preferred, so it is the primary.
    models = ["Main", "Spare", "other"]
    a, b, c = Mock(f, "a", models), Mock(f, "b", models, "Spare"), Mock(f, "c", models, "other")
    f.start_olla([endpoint(m, p, 2, models) for m, p in ((a, 100), (b, 90), (c, 80))],
                 model_aliases={"default": ["Main", "Spare"]})

    def seen(reply, mock):
        return reply.status, reply.endpoint, reply.model, mock.last_request()["body"]["model"]

    chat = Chat(f, "default chat", "default")
    got = seen(chat.say(), b)
    f.check("a loaded member answers under its own name", got == (200, "b", "Spare", "Spare"), got)
    got = seen(f.send([user("anthropic default")], "default", path=ANTHROPIC), b)
    f.check("the Anthropic route picks it too", got == (200, "b", "Spare", "Spare"), got)
    replies = [chat.say() for _ in range(3)]
    got = {(r.endpoint, r.model, r.sticky) for r in replies}
    f.check("the chat stays with that member", got == {("b", "Spare", "hit")}, got)
    f.check("nothing was loaded or swapped", total_swaps(a, b, c) == 0 and a.stats()["loads"] == 0,
            [m.stats() for m in (a, b, c)])

    fill = [f.send([user(f"fill {i}")], "default", stream=True) for i in range(2)]
    f.check("b is full", {r.endpoint for r in fill} == {"b"}, [r.endpoint for r in fill])
    got = seen(f.send([user("one more")], "default"), a)
    f.check("an empty host loads the primary", got == (200, "a", "Main", "Main"), got)
    r = f.send([user("exact")], "Main")
    f.check("a concrete name ignores the group", (r.endpoint, a.last_request()["body"]["model"]) == ("a", "Main"), r.endpoint)


def scenario_quality(f):
    models = ["Big", "Mid", "Small"]
    a, b, c = Mock(f, "a", models), Mock(f, "b", models, "Mid"), Mock(f, "c", models, "Small")
    d = Mock(f, "d", ["Huge"], "Huge")
    f.start_olla([endpoint(a, 100, 2, models), endpoint(b, 90, 2, models), endpoint(c, 80, 2, models),
                  endpoint(d, 10, 2, ["Huge"])],
                 quality_tiers=[{"name": "frontier", "models": ["Huge"]}, {"name": "agent", "models": ["Big", "Mid"]},
                                {"name": "chat", "models": ["Small"]}])

    def ask(model, headers=None, **kw):
        r = f.send([user(f"ask {model} {headers}")], model, headers=headers, **kw)
        return r.endpoint, r.model, r.degraded

    chat = Chat(f, "class chat", "min:agent")
    replies = [chat.say() for _ in range(4)]
    got = {(r.endpoint, r.model) for r in replies}
    f.check("a loaded class member answers", got == {("b", "Mid")}, got)
    got = [r.sticky for r in replies]
    f.check("a class chat is recognised on later turns", got == ["miss", "hit", "hit", "hit"], got)
    f.check("the backend receives its own model name", b.last_request()["body"]["model"] == "Mid")
    got = ask("min:agent", path=ANTHROPIC)
    f.check("the Anthropic route answers a class", got == ("b", "Mid", None), got)
    got = ask("Big", {"X-Olla-Min-Quality": "agent"})
    f.check("the header allows a loaded substitute", got == ("b", "Mid", None), got)
    f.check("the header stops at the gateway", "X-Olla-Min-Quality" not in b.last_request()["headers"])
    for i in range(2):
        f.send([user(f"fill {i}")], "min:agent", stream=True)
    got = ask("min:chat")
    f.check("a loaded lower tier beats loading a higher one", got == ("c", "Small", None), got)
    f.check("nothing was loaded or swapped", total_swaps(a, b, c) == 0 and a.stats()["loads"] == 0,
            [m.stats() for m in (a, b, c)])
    f.close_streams()

    got = ask("min:frontier")
    f.check("the best tier is not marked while it is up", got == ("d", "Huge", None), got)
    d.stop()
    wait_for(lambda: "d" not in f.healthy(), 45, "the frontier host to be marked offline")
    for path in (OPENAI, ANTHROPIC):
        r = f.send([user("next best")], "min:frontier", path=path)
        got = (r.model, r.degraded)
        f.check(f"then the next tier answers, marked ({path})", got == ("Mid", "min=frontier got=agent"), got)
        r = f.send([user("x")], "min:genius", path=path)
        f.check(f"an unknown tier is a JSON 400 ({path})",
                r.status == 400 and "genius" in json.loads(r.body)["error"]["message"], f"{r.status} {r.body}")


def scenario_drain(f):
    a, _, _ = trio(f, tps=4, chunks=16)  # a 4s stream
    stream = f.send([user("long answer")], stream=True)
    f.check("stream starts on a", stream.endpoint == "a", stream.endpoint)
    a.stop(wait=False)
    time.sleep(0.3)
    got = [f.send([user(f"during drain {i}")]) for i in range(5)]
    f.check("new requests go elsewhere during the drain",
            all((r.status, r.endpoint) == (200, "b") for r in got), [(r.status, r.endpoint) for r in got])
    f.check("the host is still draining", a.proc.poll() is None)
    body = stream.drain()
    f.check("the active stream finishes", b"[DONE]" in body, f"{len(body)} bytes")
    a.proc.wait(10)


def scenario_headers(f):
    a, b = Mock(f, "a", ["m"], "m"), Mock(f, "b", ["only-b"], "only-b")
    f.start_olla([endpoint(a, 100, 8, ["m"]),
                  endpoint(b, 90, 8, ["only-b"], headers={"X-Saguaro-Priority": "low"})])
    high = {"X-Saguaro-Priority": "high"}

    def seen(mock):
        req = mock.last_request()
        return req["headers"].get("X-Saguaro-Priority"), req["body"].get("priority")

    r = f.send([user("hi")], headers=high, priority="high")
    f.check("no rank is reported unless enabled", r.rank is None, r.rank)
    f.check("header and body priority reach the backend", seen(a) == (["high"], "high"), seen(a))
    f.send([user("hi")], headers=high, path=ANTHROPIC)
    f.check("header survives Anthropic translation", seen(a)[0] == ["high"], seen(a))
    f.check("a translated body comes with its length", int(a.last_request()["headers"].get("Content-Length", ["0"])[0]) > 0, a.last_request()["headers"])
    f.send([user("hi")], "only-b", headers=high)
    f.check("endpoint headers override the client's", seen(b)[0] == ["low"], seen(b))


def pair(f, xs, ys, peer_priority=50, x_side=None, y_side=None, y_bin=None):
    """Two Ollas that list each other as a peer. xs and ys are their own endpoints. y_bin runs
    the second one from another binary."""
    y = f.sibling("y")
    y.olla_bin = y_bin or y.olla_bin
    ports = free_port(), free_port()
    # Without swap_protect the ranking depends only on what the checks hold open.
    proxy = {"model_affinity": {"hot_overflow": 2, "swap_protect": "0s"}}
    for side, own, port, other, extra in ((f, xs, *ports, x_side or {}), (y, ys, *reversed(ports), y_side or {})):
        for e in own:
            e.pop("_models")
        peer = {"name": "peer", "url": f"http://127.0.0.1:{other}", "peer": True, "priority": peer_priority,
                "check_interval": "2s", "check_timeout": "1s"}
        extra = dict(extra)
        if peer_key := extra.pop("peer_key", None):
            peer["auth"] = {"type": "bearer", "token": peer_key}
        peer.update(extra.pop("peer", {}))
        side.start_olla([*own, peer], proxy={**proxy, **extra.pop("proxy", {})}, port=port, wait=False, **extra)
    for side, own in ((f, xs), (y, ys)):
        wait_for(lambda: side.healthy() >= {"peer", *(e["name"] for e in own)}, 25, "both Ollas healthy")
    return y


def fleet_report(f, key=None):
    status, report = get_json(f.port, "/olla/fleet", headers=bearer(key))
    return status, {m["id"]: m for m in report["data"]}


def listed(f, key=None):
    return {m["id"] for m in get_json(f.port, "/olla/proxy/v1/models", headers=bearer(key))[1]["data"]}


def ran_on(mocks, text):
    """The mock whose latest request contains text."""
    for m in mocks:
        with contextlib.suppress(OSError, ValueError):
            if text in json.dumps(m.last_request().get("body")):
                return m.name
    return None


def scenario_peers(f):
    a = Mock(f, "a", ["m1", "m2", "x-only"], "m1")
    c = Mock(f, "c", ["m1", "m2", "y-only"], "m2")
    y = pair(f, [endpoint(a, 100, 2, ["m1"])], [endpoint(c, 100, 2, ["m1"])])
    wait_for(lambda: "y-only" in listed(f) and "x-only" in listed(y), 20, "models listed across peers")
    wait_for(lambda: fleet_report(y)[1]["m2"]["step"] == "loaded", 10, "loaded models reported")
    time.sleep(2.2)  # one more poll, so each side has the other's report

    _, report = fleet_report(y)
    f.check("the report covers only its own hosts", set(report) == {"m1", "m2", "y-only"}, set(report))
    runs = get_json(y.port, "/version")[1]["version"]
    seen_as = {e["name"]: e.get("host", {}) for e in get_json(f.port, "/internal/status/endpoints")[1]["endpoints"]}
    f.check("each shows the version of the other", seen_as["peer"] == {"program": "Cholla", "version": runs}, (runs, seen_as))
    m2 = report["m2"]
    f.check("the report gives slots per step", (m2["loaded"], m2["free"], m2["slots"]["overflow"]) == (True, 2, 2), m2)

    f.send([user("hold a")], model="m1", stream=True)
    r = f.send([user("loaded on the peer")], model="m2")
    f.check("a model loaded on the peer is not swapped in at home",
            (r.endpoint, a.stats()["swaps"], ran_on([a, c], "loaded on the peer")) == ("peer", 0, "c"),
            (r.status, r.endpoint, a.stats()))
    r = f.send([user("loaded here")], model="m1")
    f.check("own host comes first when it is as good", r.endpoint == "a", r.endpoint)
    f.close_streams()

    r = f.send([user("only over there")], model="y-only")
    f.check("the peer's own models can be used", (r.status, r.endpoint) == (200, "peer"), (r.status, r.endpoint))
    r = y.send([user("came through an olla")], model="x-only", headers={"Via": "1.1 olla/v1"})
    f.check("a forwarded request is never sent to a peer",
            r.status in (404, 503) and ran_on([a, c], "came through an olla") is None, (r.status, r.endpoint))

    # y-only is loaded on c now. Load m2 again and take every slot, overflow included.
    for i in range(4):
        y.send([user(f"fill {i}")], model="m2", stream=True, headers={"Via": "1.1 olla/v1"})
    wait_for(lambda: fleet_report(y)[1]["m2"]["step"] == "shared", 5, "peer full")
    time.sleep(2.2)
    r = f.send([user("peer is full")], model="m2")
    f.check("a full peer is left alone", r.endpoint == "a", r.endpoint)


def scenario_peers_down(f):
    a, c = Mock(f, "a", ["m1", "m2"], "m1"), Mock(f, "c", ["m1", "m2"], "m2")
    y = pair(f, [endpoint(a, 100, 2, ["m1"])], [endpoint(c, 100, 2, ["m1"])])
    wait_for(lambda: fleet_report(y)[1]["m2"]["step"] == "loaded", 10, "loaded models reported")
    time.sleep(2.2)

    # A check every 2 s, looked at once a second, comes after 3 s at the latest. A host of one's own
    # is down with the first that fails, a peer with the third (offline_after).
    check, margin = 3, 2
    peer_down = 3 * check
    c.proc.kill()
    c.proc.wait(5)
    r = f.send([user("retry at home")], model="m2")
    f.check("a request the peer had no host for is retried", (r.status, r.endpoint) == (200, "a"), (r.status, r.endpoint, r.body[:200]))
    took = wait_for(lambda: "peer" not in f.healthy(), peer_down + margin, "peer without hosts seen as down")
    f.check(f"a peer without hosts goes down ({took:.1f}s)", took < peer_down + 1)
    f.check("it reports 503", fleet_report(y) == (503, {}), fleet_report(y))
    r = y.send([user("borrow a host")], model="m2")
    f.check("its own users still reach the other side", (r.status, r.endpoint) == (200, "peer"), (r.status, r.endpoint))

    a.proc.kill()
    wait_for(lambda: not f.healthy() and not y.healthy(), check + peer_down + margin, "both sides down")
    time.sleep(3)
    f.check("two Ollas without hosts do not keep each other up", not f.healthy() and not y.healthy())
    start = time.monotonic()
    r = f.send([user("nobody home")], model="m2")
    f.check("requests then fail at once", r.status in (404, 502, 503) and time.monotonic() - start < 2, r.status)

    a.start()
    wait_for(lambda: "peer" in y.healthy(), 15, "peer back")
    f.check("the peer comes back with its host", y.healthy() == {"peer"}, y.healthy())


def shown_behind(f, peer="peer"):
    """The hosts that the status shows behind a peer, by name."""
    entries = get_json(f.port, "/internal/status/endpoints")[1]["endpoints"]
    return {h["name"]: h for e in entries if e["name"] == peer for h in e.get("hosts", [])}


def saguaro_pair(f, show=True, y_bin=None):
    """Two gateways that list each other, each with two Saguaros of the same names. The far one
    lets the near one use only its first."""
    GIB = 1 << 30
    hosts = {}
    for side in "xy":
        for name in ("gpu", "spare"):
            host = hosts[side + name] = Saguaro(f, name, ["deep"])
            host.set(settle=False, capacity=True, context=4000, installed={
                "deep": {"slots": 4, "context": 4000, "aliases": ["nick"]}, f"small-{side}": {"slots": 2, "context": 2000}},
                extra={"hardware": {"cards": [{"name": f"card-{side}", "vram_total": 16 * GIB, "vram_used": 8 * GIB}]}})
    hold = f.dir / "secret.hold"
    key = {side: f"gateway-{side}-0123456789" for side in "xy"}

    def side(me, other):
        # show is True, False or None: what the operator wrote for the client that may see them.
        may = {} if show is None else {"show_hosts": show}
        return {
            "peer_key": key[me],
            "peer": {"max_active": 3},
            "proxy": {"queue": {"enabled": True, "max_wait": "20s"}},
            "clients": [
                # A limit of its own, so that the gateway it belongs to has a share to be told.
                {"name": f"secret-{other}", "key": key[other], "max_concurrent": 8, "keychain": {"gpu": {"key": f"{other}-on-gpu"}}, **may},
                {"name": "user", "key": f"user-of-{me}-0123456789", "keychain": {"gpu": {"key": "u-on-gpu"}, "spare": {"key": "u-on-spare"}, "peer": {"key": key[me]}}},
                {"name": "closed", "key": f"closed-of-{me}-0123456789", "keychain": {"gpu": {"key": f"{me}-on-gpu"}}, "show_hosts": False},
                {"name": "limited", "key": f"limited-of-{me}-0123456789", "keychain": {"gpu": {"key": f"{me}-on-gpu"}}, "show_hosts": "limited"},
            ],
        }

    def own(side):
        return [saguaro_endpoint(hosts[side + n], 100, 4, ["deep"], **({"hold_files": [str(hold)]} if side + n == "ygpu" else {}))
                for n in ("gpu", "spare")]

    y_side = side("y", "x")
    if y_bin:
        for client in y_side["clients"]:
            client.pop("show_hosts", None)
    y = pair(f, own("x"), own("y"), x_side=side("x", "y"), y_side=y_side, y_bin=y_bin)
    return y, hosts, hold, key


def scenario_peers_hosts(f):
    y, hosts, hold, key = saguaro_pair(f)
    for side in (f, y):  # each hears of the other's hosts by an open request of its own
        wait_for(lambda: shown_behind(side).get("gpu", {}).get("host"), 15, "the host behind the peer")
    gpu = shown_behind(f)["gpu"]
    f.check("only hosts that the client may use are shown, and no peer of the peer", set(shown_behind(f)) == {"gpu"} == set(shown_behind(y)), shown_behind(f))
    own = {e["name"]: e for e in get_json(y.port, "/internal/status/endpoints")[1]["endpoints"]}["gpu"]
    same = ("type", "status", "loaded_models", "installed_models", "host")
    # When a request last needed a model is not passed on.
    want = {k: [{n: v for n, v in m.items() if n != "last_needed"} for m in own[k]] if k == "loaded_models" else own[k] for k in same}
    got = {k: gpu[k] for k in same}
    f.check("with all that the peer itself shows of it", got == want and got["host"]["hardware"]["cards"][0]["name"] == "card-y", (got, want))
    f.check("and its places", gpu["places"]["max_active"] == 4, gpu["places"])
    f.check("and what may be used of it from here", gpu.get("share", {}).get("places") == 4 and gpu["share"]["in_use"] == 0, gpu.get("share"))

    def raw(who, query=""):
        return json.dumps(get_json(y.port, f"/olla/fleet{query}", headers=bearer(who))[1])

    asked = raw(key["x"], "?hosts=")
    f.check("the report has no addresses, clients or keys", not any(s in asked for s in ("127.0.0.1", "secret", "0123456789")), asked)
    f.check("the hosts are only sent when asked for", '"hosts"' not in raw(key["x"]))
    f.check("nor to another client", '"hosts"' not in raw("closed-of-y-0123456789", "?hosts="))
    f.check("and to a client that wrote nothing, all of them", '"hosts"' in raw("user-of-y-0123456789", "?hosts="))

    shown = json.loads(raw("limited-of-y-0123456789", "?hosts="))
    far = {h["name"]: h for h in shown["hosts"]}
    f.check("a client with show_hosts: limited sees its own share of each host",
            bool(far) and all(h.get("for_you", {}).get("places") for h in far.values()), far)
    f.check("and nothing of the places of the host, of what runs there, or of the machine",
            not any(s in raw("limited-of-y-0123456789", "?hosts=") for s in ("places\":{", "hardware", "loaded_models", "overtake", "running")), shown)
    f.check("nor of the room this gateway has", shown["free"] == 0 and
            all(m["slots"]["loaded"] == 0 and m["slots"]["empty"] == 0 and not m["free"] for m in shown["data"]), shown["data"])

    y.send([user("busy")], model="deep", stream=True, headers=bearer(key["x"]))
    took = wait_for(lambda: shown_behind(f)["gpu"]["places"]["running"] == 1, 6, "a taken place shown")
    f.check(f"a taken place is shown ({took:.1f}s)", took < 4)
    took = wait_for(lambda: shown_behind(f)["gpu"]["share"]["in_use"] == 1, 6, "our request counted against the share")
    f.check(f"and it counts against what may be used of it ({took:.1f}s)", took < 4)

    page = get_json(f.port, "/internal/status/models?catalogue=true")[1]["catalogue"]
    columns = [(h["name"], h.get("via")) for h in page["hosts"]]
    f.check("the models page has a column for it", columns == [("gpu", None), ("spare", None), ("peer", None), ("gpu", "peer")], columns)
    marks = {m["name"]: m["marks"][3]["state"] for m in page["models"]}
    f.check("with what it has of each model", marks.items() >= {"deep": "loaded", "small-y": "installed", "small-x": "absent"}.items(), marks)

    # The peer has nothing else to offer now, so it goes down, but its host is still shown.
    y.close_streams()
    hold.write_text("secret note")
    wait_for(lambda: shown_behind(f)["gpu"].get("paused") == "held", 10, "the hold shown")
    wait_for(lambda: "peer" not in f.healthy(), 10, "peer without a free host seen as down")
    time.sleep(7)
    gpu = shown_behind(f)["gpu"]
    f.check("a held host stays in view while the peer can serve nothing", (gpu["status"], gpu.get("paused")) == ("healthy", "held"), gpu)
    f.check("without the note or its file", "secret" not in json.dumps(gpu), gpu)
    hold.unlink()
    wait_for(lambda: "peer" in f.healthy() and not shown_behind(f)["gpu"].get("paused"), 15, "the end of the hold")

    hosts["ygpu"].stop()
    took = wait_for(lambda: shown_behind(f)["gpu"]["status"] == "offline", 15, "the host shown as offline")
    f.check(f"a host that goes down is shown so ({took:.1f}s)", True)
    y.proc.kill()
    took = wait_for(lambda: shown_behind(f)["gpu"]["status"] == "unknown", 25, "a peer that is gone")
    gpu = shown_behind(f)["gpu"]
    f.check(f"nothing is claimed about the hosts of a peer that is gone ({took:.1f}s)", not gpu.get("loaded_models") and not gpu.get("places"), gpu)


def scenario_peers_named_hosts(f):
    """What a gateway may ask of another that shows it its hosts: one of them, or one of several."""
    y, hosts, hold, key = saguaro_pair(f)

    def ask(names, who=key["x"], stream=False, model="deep", **headers):
        return y.send([user(f"for {names}")], model=model, stream=stream, headers={"Via": "1.1 olla/v1", "X-Olla-Host": names, **bearer(who), **headers})

    def told(r):
        return r.status, r.endpoint, r.headers.get("X-Olla-Unserved")

    def report(query="?hosts=&states="):
        return get_json(y.port, f"/olla/fleet{query}", headers=bearer(key["x"]))[1]

    f.check("the named host answers", told(ask("gpu")) == (200, "gpu", None))
    for names in ("spare", "nowhere", "peer", "peer/gpu", "x/gpu"):
        r = ask(names)
        f.check(f"{names} is refused, with a mark that no such host is there", told(r) == (404, None, "no-host"), (told(r), r.body))
    for names in ("", "gpu,", "gp\u00fc", "gpu%0", "gpu," * 3000 + "gpu"):
        r = ask(names)
        f.check(f"a bad list is refused ({names[:8]!r})", told(r) == (400, None, "true"), told(r))
    r = ask("nowhere", who="user-of-y-0123456789")
    f.check("for a client without show_hosts the header does not exist", r.status == 200, told(r))

    first = report()
    f.check("the report says what may be used", first.get("abilities") == ["host"] and first.get("host_names") == ["gpu"]
            and first["hosts"][0]["for_you"]["free"] == 4 == first["hosts"][0]["for_you"]["places"], first)
    f.check("and only to one that asks", "for_you" not in json.dumps(report("?hosts=")) and "abilities" not in report("?hosts="))

    # From now on that client may use both hosts, and there only one at a time.
    def both(config):
        config["clients"][0]["keychain"] = {"gpu": {"key": "x-on-gpu", "max_concurrent": 1}, "spare": {"key": "x-on-spare", "max_concurrent": 1}}
    y.change(both)
    wait_for(lambda: report().get("host_names") == ["gpu", "spare"], 10, "the second host in the report")
    known = report()
    have = f"&states={'.'.join(h['state'] for h in known['hosts'])}&details={'.'.join(h['revision'] for h in known['hosts'])}"
    got = {}

    def listen():
        query = f"/olla/fleet?wait=5s&hosts=x&after={known['revision']}{have}"
        got["report"] = get_json(y.port, query, headers=bearer(key["x"]), timeout=10)[1]
        got["at"] = time.monotonic()

    news = threading.Thread(target=listen, daemon=True)
    news.start()
    time.sleep(0.5)
    began = time.monotonic()
    busy = ask("gpu", stream=True)
    news.join(8)
    changed = got["report"].get("hosts", [])
    f.check(f"a taken place is told at once, and only of that host ({got['at'] - began:.2f}s)", got["at"] - began < 1
            and [(h["name"], h["for_you"]["free"], "details" in h) for h in changed] == [("gpu", 0, False)], changed)

    wait = {"X-Olla-Peer-Wait": "15s; id=one"}
    mine = Later(y, [user("waits")], model="deep", headers={"Via": "1.1 olla/v1", "X-Olla-Host": "gpu", **wait, **bearer(key["x"])})
    f.check("a request for a full host waits there, though another is free", mine.waits(1.5), mine.result(0))
    r = ask("spare, gpu")
    f.check("one of several takes the host that is free", told(r) == (200, "spare", None), told(r))
    conn = http.client.HTTPConnection("127.0.0.1", y.port, timeout=5)
    conn.request("POST", "/olla/fleet?recall=one", headers=bearer(key["x"]))
    back = json.loads(conn.getresponse().read())
    conn.close()
    f.check("it can be asked back", back == {"given_back": True} and mine.result(3)[1] == 503 and mine.reply.headers.get("X-Olla-Unserved") == "waiting", (back, mine.result(0)))
    busy.close()

    hold.touch()
    wait_for(lambda: next(h for h in report()["hosts"] if h["name"] == "gpu").get("paused") == "held", 10, "the hold in the report")
    held = next(h for h in report()["hosts"] if h["name"] == "gpu")
    r = ask("gpu")
    f.check("a held host is not used, and no other instead", r.status >= 500 and told(r)[2] and held["for_you"]["free"] == 0, (told(r), held))
    counts = {n: get_json(hosts[n].port, "/_mock/stats")[1]["by_path"] for n in ("xgpu", "xspare")}
    f.check("nothing went on to the other gateway", not any("completions" in p for c in counts.values() for p in c), counts)


def scenario_peers_hosts_off(f):
    y, _, _, key = saguaro_pair(f, show=False)
    time.sleep(4)
    f.check("with show_hosts: false nothing is shown", shown_behind(f) == {} == shown_behind(y), shown_behind(f))


def scenario_peers_hosts_older(f):
    if not f.old_peer:
        f.check("needs --old-peer", None)
        return
    y, _, _, key = saguaro_pair(f, y_bin=f.old_peer)
    time.sleep(4)
    f.check("an older peer is shown as before", shown_behind(f) == {} and "peer" in f.healthy())
    f.check("and does not mind one that offers its hosts", "peer" in y.healthy())
    r = f.send([user("over there")], model="small-y", headers=bearer("user-of-x-0123456789"))
    f.check("requests go through", (r.status, r.endpoint) == (200, "peer"), (r.status, r.endpoint, r.body[:200]))


def scenario_peers_sticky(f):
    a = Mock(f, "a", ["other"], "other")
    c, d = Mock(f, "c", ["m"], "m"), Mock(f, "d", ["m"], "m")
    y = pair(f, [endpoint(a, 100, 2, ["other"])], [endpoint(c, 100, 2, ["m"]), endpoint(d, 90, 8, ["m"])])
    wait_for(lambda: "m" in listed(f), 20, "models listed across peers")
    for i in range(2):
        y.send([user(f"hold c {i}")], stream=True)
    chats = {s: Chat(f, f"{s} across peers", style=s) for s in ("openai", "openai-tools", "anthropic", "anthropic-tools")}
    first = {s: (chat.say().endpoint, ran_on([c, d], f"{s} across peers")) for s, chat in chats.items()}
    f.check("chats start on the peer's second host", set(first.values()) == {("peer", "d")}, first)
    f.close_streams()
    for style, chat in chats.items():
        seen = []
        for _ in range(3):
            r = chat.say()
            seen.append((r.status, r.endpoint, r.sticky, ran_on([c, d], f"{style} across peers")))
        f.check(f"{style}: stays there once a better host is free", set(seen) == {(200, "peer", "hit", "d")}, seen)


def scenario_peers_clients(f):
    # Each side has two users of its own and lets in the other side's two, capped and
    # without a key back to where they came from. This is the setup in examples/olla-peers.
    a, c = Mock(f, "a", ["m", "x-only"], "m"), Mock(f, "c", ["m", "y-only"], "m")
    # x-few is limited at the other side, and x-lost has a key the other side does not know.
    key = {f"{u}@{s}": f"{u}-at-{s}-0123456789" for u in ("x-main", "x-batch", "x-few", "x-lost", "y-main", "y-batch") for s in "xy"}

    def side(me, other, host):
        def user_entry(name, peer=None, **extra):
            chain = {host: {"key": f"{name}-on-{host}"}, **({"peer": {"key": key[peer]}} if peer else {})}
            return {"name": name, "key": key[f"{name}@{me}"], "keychain": chain, **extra}
        return {
            "peer_key": key[f"{me}-main@{other}"], "proxy": {"rank_routing": {"enabled": True}},
            "clients": [user_entry(f"{me}-main", f"{me}-main@{other}"),
                        user_entry(f"{me}-batch", f"{me}-batch@{other}", max_rank=2),
                        user_entry(f"{other}-main", max_rank=5), user_entry(f"{other}-batch", max_rank=2)],
        }

    x_side, y_side = side("x", "y", "a"), side("y", "x", "c")
    for name in ("x-few", "x-lost"):
        x_side["clients"].append({"name": name, "key": key[f"{name}@x"],
                                  "keychain": {"a": {"key": f"{name}-on-a"}, "peer": {"key": key[f"{name}@y"]}}})
    y_side["clients"].append({"name": "x-few", "key": key["x-few@y"], "keychain": {"c": {"key": "x-few-on-c"}}, "requests_per_minute": 1})
    y = pair(f, [endpoint(a, 100, 1, ["m"])], [endpoint(c, 100, 4, ["m"])], x_side=x_side, y_side=y_side)
    main, batch = bearer(key["x-main@x"]), bearer(key["x-batch@x"])
    wait_for(lambda: "y-only" in listed(f, key["x-main@x"]) and "x-only" in listed(y, key["y-main@y"]), 20, "models listed")
    time.sleep(2.2)

    def seen(mock):
        h = mock.last_request()["headers"]
        return h.get("Authorization"), (h.get("X-Saguaro-Priority") or [None])[0]

    r = f.send([user("home")], headers=main)
    f.check("at home the host sees the user's key for it", (r.endpoint, seen(a)[0]) == ("a", ["Bearer x-main-on-a"]), (r.status, r.endpoint, seen(a)))
    for name, headers, want in (("x-main", main, "x-main-on-c"), ("x-batch", batch, "x-batch-on-c")):
        r = f.send([user(f"{name} abroad")], model="y-only", headers=headers)
        f.check(f"{name}: the peer's host sees that user's key there", (r.status, r.endpoint, seen(c)[0]) == (200, "peer", [f"Bearer {want}"]),
                (r.status, r.endpoint, seen(c)))
    r = f.send([user("anthropic abroad")], model="y-only", path=ANTHROPIC, headers={"X-Api-Key": key["x-main@x"]})
    f.check("Anthropic clients cross too", (r.status, seen(c)[0]) == (200, ["Bearer x-main-on-c"]), (r.status, seen(c)))
    f.send([user("claims high")], model="y-only", headers={**batch, "X-Saguaro-Priority": "high"})
    got = seen(c)[1], c.last_request()["headers"].get("X-Saguaro-Rank")
    f.check("a cap at home holds on the peer's host, in words too", got == ("low", ["2"]), got)

    report = fleet_report(y, key["x-main@y"])[1]
    f.check("a visitor's report covers only the other side's hosts", "y-only" in report and "x-only" not in report, set(report))
    f.check("the report needs a key", get_json(y.port, "/olla/fleet")[0] == 401)
    r = y.send([user("bounce")], model="x-only", headers=bearer(key["x-main@y"]))
    f.check("a visitor cannot be sent back", r.status in (404, 503) and ran_on([a, c], "bounce") is None, (r.status, r.endpoint))
    r = y.send([user("wrong side")], headers=main)
    f.check("a key works only at its own Olla", r.status == 401, r.status)

    few, lost = bearer(key["x-few@x"]), bearer(key["x-lost@x"])
    got = [f.send([user("few")], model="y-only", headers=few) for _ in range(2)]
    f.check("a limit at the peer is passed on when only the peer has the model",
            [r.status for r in got] == [200, 429] and "Retry-After" in got[1].headers and b"rate_limit_error" in got[1].body,
            [(r.status, dict(r.headers), r.body) for r in got])
    r = f.send([user("few")], model="y-only", path=ANTHROPIC, headers=few)
    f.check("in the format of the API in use", r.status == 429 and "Retry-After" in r.headers and json.loads(r.body)["type"] == "error", (r.status, r.body))
    r = f.send([user("lost")], model="y-only", headers=lost)
    f.check("so is a refused key", r.status == 401, (r.status, r.body))

    f.send([user("hold a")], stream=True, headers=main)
    for name, headers in (("a limit", few), ("a refused key", lost)):
        big = f"{name} " + "x" * 3_000_000
        r = f.send([user(big)], headers=headers)
        f.check(f"{name} at the peer sends the work elsewhere", (r.status, r.endpoint) == (200, "a"), (r.status, r.endpoint, r.body[:200]))
    f.check("and the peer stays in use", "peer" in f.healthy(), f.healthy())
    # The other side's host has been answering with y-only, and its report says so.
    wait_for(lambda: fleet_report(y, key["x-main@y"])[1]["m"]["step"] == "idle_swap", 5, "the peer to report its loaded model")
    time.sleep(0.5)
    r = f.send([user("one over")], stream=True, headers=main)
    f.check("a full host takes one more before the peer changes its model",
            (r.status, r.endpoint, c.stats()["loaded"]) == (200, "a", "y-only"), (r.status, r.endpoint, c.stats()))
    r = f.send([user("two over")], stream=True, headers=batch)
    f.check("then the peer does, with that user's key", (r.status, r.endpoint, seen(c)[0], c.stats()["loaded"])
            == (200, "peer", ["Bearer x-batch-on-c"], "m"), (r.status, r.endpoint, seen(c), c.stats()))
    f.close_streams()
    # Or the next one finds a still full and goes to the peer.
    wait_for(lambda: a.stats()["in_flight"] == 0, 5, "a to be free again")
    time.sleep(0.5)
    f.send([user("hold a")], stream=True, headers=main)
    wait_for(lambda: fleet_report(y, key["x-main@y"])[1]["m"]["free"] == 4, 5, "the peer's places to be free again")
    time.sleep(0.5)
    chat_main, chat_batch = Chat(f, "overflow main"), Chat(f, "overflow batch")
    got = [(chat.say(headers=h).endpoint, chat.say(headers=h).endpoint) for chat, h in ((chat_main, main), (chat_batch, batch))]
    f.check("both users overflow to the peer and stay there", got == [("peer", "peer")] * 2, got)
    c.proc.kill()
    c.proc.wait(5)
    f.close_streams()
    r = f.send([user("peer lost its host")], headers=main)
    f.check("work goes home when the peer has no host", (r.status, r.endpoint) == (200, "a"), (r.status, r.endpoint))


def scenario_peers_rank(f):
    """Every Olla applies its own limit to the rank of what comes from another one."""
    a, s = Mock(f, "a", ["m"], "m"), Saguaro(f, "s", ["far"])
    s.set(settle=False, capacity=True, extra={"priority_range": [0, 9]})
    home, away, back = "alice-at-x-0123456789", "alice-at-y-0123456789", "y-at-x-0123456789"
    (f.dir / "ranking.yaml").write_text("ranking: [far, m]\ntasks: {voice: {at_least: far, rank: 9}}\n")
    y = pair(f, [endpoint(a, 100, 2, ["m"])], [saguaro_endpoint(s, 100, 0, ["far"])],
             x_side={"peer_key": away, "clients": [{"name": "alice", "key": home, "keychain": {"a": {"shared": True}, "peer": {"key": away}}, "max_rank": 9},
                                                       {"name": "y", "key": back, "keychain": {"a": {"shared": True}}}],
                     "model_ranking_file": str(f.dir / "ranking.yaml")},
             y_side={"peer_key": back, "proxy": {"queue": QUEUE}, "clients": [{"name": "x", "key": away, "keychain": {"s": {"shared": True}}, "max_rank": 5},
                                                            {"name": "local", "key": home, "keychain": {"s": {"shared": True}}, "max_rank": 9}]})
    wait_for(lambda: "far" in listed(f, home), 20, "models listed across peers")
    time.sleep(2.2)

    def ranks():
        lines = (y.dir / "olla.log").read_text().splitlines(keepends=True)
        return [e["rank"] for line in lines if line.endswith("\n") and '"Request completed"' in line and "rank" in (e := json.loads(line))]

    def ask(where=f, model="far", rank=None, **body):
        n = f"rank {time.monotonic()}"
        before = len(ranks())
        r = where.send([user(n)], model, headers={**bearer(home), **({"X-Saguaro-Rank": str(rank)} if rank is not None else {})}, **body)
        got = s.last_request()
        # The line is written after the answer has gone out.
        wait_for(lambda: len(ranks()) > before, 5, "the request in the log")
        fields = {k for k in got["body"] if k.lower() in ("rank", "priority")}
        return r.status, (got["headers"].get("X-Saguaro-Rank") or [None])[0], (got["headers"].get("X-Saguaro-Priority") or [None])[0], fields, ranks()[-1]

    for label, want, kw in [
        ("a rank of 9 counts as 5 there", 5, {"rank": 9}), ("one below the limit stays", 2, {"rank": 2}),
        ("a body cannot get past it", 5, {"rank": 1, "Priority": "high", "priority": 9, "Rank": 9}), ("nor a task", 5, {"model": "voice"}),
    ]:
        if "Rank" in kw:  # the field counts before the header
            kw = {k: v for k, v in kw.items() if k not in ("rank", "Rank")} | {"extra_rank": True}
        extra = kw.pop("extra_rank", False)
        got = ask(**kw) if not extra else ask(**kw, RANK=9)
        f.check(label, got == (200, str(want), None, set(), want), got)
    s.set(extra={"priority_range": None})
    got = ask(rank=9)
    f.check("nor does an old host hear that it is urgent", got == (200, "5", None, set(), 5), got)
    got = ask(y, rank=9)
    f.check("which it does from who may say so", got == (200, "9", "high", set(), 9), got)
    got = ask(y, rank=0)
    f.check("0 becomes 1 on the way out only", got == (200, "1", None, set(), 0), got)


def scenario_peers_rank_plain(f):
    """A peer that has no reason to know a Saguaro's header hears the lowered rank as well."""
    key, b = "alice-at-x-0123456789", Mock(f, "b", ["m"], "m")
    y, port = f.sibling("y"), free_port()
    y.start_olla([endpoint(b, 100, 0, ["m"])], port=port, proxy={"rank_routing": {"enabled": True}})
    f.start_olla([{"name": "peer", "url": f"http://127.0.0.1:{port}", "peer": True, "priority": 50, "check_interval": "2s", "check_timeout": "1s", "_models": ["m"]}], key=key,
                 clients=[{"name": "alice", "key": key, "keychain": {"peer": {"shared": True}}, "max_rank": 2}])
    log = y.dir / "olla.log"

    def rank_there(headers, extra):
        text = f"plain {time.monotonic()}"
        seen = len(log.read_text().splitlines())
        r = f.send([user(text)], "m", headers={**bearer(key), **headers}, **extra)
        ranks = []

        def logged():
            ranks[:] = [e["rank"] for line in log.read_text().splitlines()[seen:] if '"Request completed"' in line and "rank" in (e := json.loads(line))]
            return ranks
        wait_for(logged, 5, "the request in the log")
        return r.status, ranks[-1]

    for label, headers, extra, want in [
        ("no rank", {}, {}, 2), ("its own header", {"X-Saguaro-Rank": "9"}, {}, 2), ("the older header", {"X-Priority-Rank": "9"}, {}, 2),
        ("the word", {"X-Saguaro-Priority": "high"}, {}, 2), ("the body", {}, {"priority": 9}, 2), ("one below the limit", {"X-Saguaro-Rank": "1"}, {}, 1),
    ]:
        got = rank_there(headers, extra)
        f.check(f"{label} arrives within the limit", got == (200, want), got)


def scenario_defaults(f):
    """A config with only addresses works as designed, and what it switches off stays off."""
    a = Mock(f, "a", ["big", "small"], "big")

    def start(**kw):
        host = endpoint(a, 100, 1, ["big"])
        for name in ("check_interval", "check_timeout", "priority"):
            del host[name]
        f.start_with({"server": {"port": free_port()}, "discovery": {"static": {"endpoints": [host]}},
                      "model_ranking_file": ranking_file(f, "ranking: [big, small]\ntasks: {chat: small}\n"), **kw}, [host])
        return [json.loads(line) for line in (f.dir / "olla.log").read_text().splitlines() if '"Requests are shared out by these settings"' in line][-1]

    said = start()
    want = {"load_balancer": "priority", "context_fit": "on", "sticky_sessions": "on", "load_empty_at_percent": 50}
    f.check("the log says what is in force", {k: said.get(k) for k in want} == want, said)
    stats = queue_stats(f)
    f.check("requests wait, for longer than a load takes", (stats["enabled"], stats.get("max_wait")) == (True, "20m0s"), stats)
    hold = f.send([user("holds the only place")], "chat", stream=True, path="/v1/chat/completions")
    f.check("the usual path works without a prefix", hold.status == 200, hold.status)
    waiting = Later(f, [user("comes second")], model="chat")
    wait_for(lambda: queue_stats(f)["waiting"] == 1, 10, "the second to wait")
    hold.close()
    waiting.thread.join(30)
    f.check("the second got its turn", ran_on([a], "comes second") == "a")
    f.close_streams()
    f.proc.terminate()
    f.proc.wait(40)

    said = start(proxy={"queue": {"enabled": False}, "context_fit": {"enabled": False}}, quality={"downgrade_after": "0s"})
    got = {k: said.get(k) for k in ("downgrade_after", "context_fit", "queue_max_wait", "load_empty_at_percent")}
    f.check("what the config switches off is off, the rest is not",
            got == {"downgrade_after": "off", "context_fit": "off", "queue_max_wait": "off", "load_empty_at_percent": 50}, got)
    f.check("without the queue nobody waits", queue_stats(f)["enabled"] is False)


def scenario_default_name(f):
    """What answers names that nothing knows: a line in the config, changed while it runs, or the ranking's own task."""
    a, b = Mock(f, "a", ["big", "small"], "big"), Mock(f, "b", ["far"], "far")
    chat, messages, ollama = "/v1/chat/completions", "/v1/messages", "/olla/proxy/api/chat"
    ranking = ranking_file(f, "ranking: [big, small]\ntasks: {coding: big}\n")
    f.start_olla([endpoint(a, 100, 4, ["big", "small"]), endpoint(b, 90, 4, ["far"])], server={"root_routes": True},
                 default_model="far", model_ranking_file=ranking)
    unknown = lambda: get_json(f.port, "/internal/status/endpoints")[1]["unknown_names"]

    def ask(model, path=chat):
        r = f.send([user("hello")], model, path=path, max_tokens=5)
        return r.status, r.headers.get("X-Olla-Model")

    nameless = lambda path=chat: ask(None, path)

    for path in (chat, messages, ollama):
        f.check(f"an unknown name is answered at {path}", ask("gone:7b", path) == (200, "far"), ask("gone:7b", path))
        f.check(f"and none at all at {path}", nameless(path) == (200, "far"), nameless(path))
    f.check("known names keep their meaning", [ask(m)[1] for m in ("big", "small", "coding")] == ["big", "small", "big"])
    r = f.send([], "gone", path="/v1/embeddings", input="x")
    f.check("no chat model gets embeddings", r.status == 404, r.status)
    f.check("the status says what answers", unknown().get("answered_by") == "far" and {n["name"] for n in unknown()["names"]} == {"gone:7b", ""}, unknown())

    f.change(lambda c: c.update(default_model="coding"))
    wait_for(lambda: unknown().get("answered_by") == "coding", 10, "the change")
    f.check("it changes while Olla runs", ask("gone:7b") == (200, "big"), ask("gone:7b"))
    f.check("without a restart", not f.config_status().get("needs_restart"), f.config_status())
    b.stop()
    wait_for(lambda: "b" not in f.healthy(), 15, "b to be off")
    f.check("a model whose host is off is no unknown name", ask("far")[0] == 503, ask("far"))

    pathlib.Path(ranking).write_text("ranking: [big, small]\ntasks: {coding: big, default: small}\n")
    status = lambda: get_json(f.port, "/internal/status/endpoints")[1]["model_ranking"]
    wait_for(lambda: status().get("error"), 10, "the clash to show")
    f.check("two places for it are an error, and the last good state stays", "default_model" in status()["error"] and ask("gone")[1] == "big", status())
    f.change(lambda c: c.pop("default_model"))
    wait_for(lambda: not status().get("error") and unknown().get("answered_by") == "default", 15, "the ranking's task")
    f.check("the task called default does it alone", ask("gone")[0] == 200 and not f.config_status().get("error"), (ask("gone"), f.config_status()))
    pathlib.Path(ranking).write_text("ranking: [big, small]\ntasks: {coding: big}\n")
    wait_for(lambda: not unknown().get("answered_by"), 10, "the default to go")
    f.check("without one it is an error", ask("gone")[0] == 404 and nameless()[0] == 400, (ask("gone"), nameless()))


def scenario_peers_names(f):
    """What a peer calls its tasks and aliases never changes what a name means here."""
    a, c = Mock(f, "a", ["big", "small", "tiny"], "big"), Mock(f, "c", ["big", "far", "chat", "old-far"], "far")
    there = f.dir / "there.yaml"
    there.write_text("ranking: [big, far]\ntasks: {default: far, old-name: far, theirs: far}\n")
    plain = "ranking: [big, small]\ntasks: {quick: small}\n"
    y = pair(f, [endpoint(a, 100, 1, ["big"])], [endpoint(c, 100, 4, ["big"])],
             x_side={"listing": "2s", "model_ranking_file": ranking_file(f, plain)},
             y_side={"model_ranking_file": str(there), "model_aliases": {"small": ["far"], "tiny": ["far"], "big": ["big"]}})
    wait_for(lambda: {"theirs", "default"} <= listed(f), 20, "the peer's names listed")

    def ask(model):
        n = f"names {time.monotonic()}"
        r = f.send([user(n)], model)
        return r.status, ran_on([a, c], n), r.model

    def warnings():
        lines = [json.loads(line) for line in (f.dir / "olla.log").read_text().splitlines() if '"WARN"' in line]
        return [e for e in lines if "already mean something here" in e["msg"]]

    got = ask("default"), ask("theirs")
    f.check("a peer's task can be used where nothing has its name", [g[:2] for g in got] == [(200, "c")] * 2, got)
    got = ask("small"), ask("tiny")
    f.check("a peer's alias does not answer for a model of a host here", got == ((200, "a", "small"), (200, "a", "tiny")), got)
    got = [n for n in listed(f) if n.startswith("min:")]
    f.check("levels are those of the ranking here", not got, got)

    ranking_file(f, "ranking: [big, small]\ntasks: {default: {at_least: small, exclude: [big], aliases: ['old-*']}, chat: {at_least: small, exclude: [big]}}\n")
    wait_for(lambda: "default" in ranking_status(f)["tasks"] or ranking_status(f).get("error"), 10, "the new ranking")
    f.check("a peer's names do not stop the file from loading", not ranking_status(f).get("error"), ranking_status(f))
    got = [ask(n) for n in ("default", "old-name", "old-far", "chat")]
    f.check("the names here count, for a task, a pattern and a model of the peer", got == [(200, "a", "small")] * 4, got)
    got = [ask("theirs")[:2]]
    y.send([user("load it there")], "big", headers={"Via": "1.1 olla/v1"})
    wait_for(lambda: fleet_report(y)[1]["big"]["step"] == "loaded", 5, "big loaded at the peer")
    time.sleep(0.5)
    f.send([user("hold a")], "big", stream=True)
    got.append(ask("big"))
    f.check("other names and a model that both have still go through the peer", got == [(200, "c"), (200, "c", "big")], got)
    f.close_streams()
    time.sleep(6)  # several listings and reports
    got = [n for e in warnings() for n in e["names"].split(", ")]
    f.check("each name is warned about once", sorted(got) == ["chat", "default", "min:big", "min:far", "old-far", "old-name", "small", "tiny"]
            and all(e["peer"] == "peer" for e in warnings()), warnings())

    ranking_file(f, plain)
    wait_for(lambda: "quick" in ranking_status(f)["tasks"], 10, "the old ranking")
    got = ask("default")[:2], ask("chat")[:2]
    f.check("a name given up here is the peer's again", got == ((200, "c"), (200, "c")), got)

    ranking_file(f, "ranking: [big, small]\ntasks: {default: {at_least: small, exclude: [big]}}\n")
    f.proc.terminate()
    f.proc.wait(40)
    f.proc = f.spawn(f.proc.args, "olla")
    wait_for(lambda: {"a", "peer"} <= f.healthy() and "theirs" in listed(f), 25, "the restart")
    got = ask("default")
    f.check("the same after a start", got == (200, "a", "small") and not ranking_status(f).get("shadowed_models"), (got, ranking_status(f)))


def other_name(f, y_bin=None):
    """A peer has a model of ours under a short name, and ours as an alias for it."""
    a, c = Mock(f, "a", ["big-long-name", "small"], "big-long-name"), Mock(f, "c", ["big", "small"], "big")
    ranking = "ranking: [%s, small]\ntasks: {chat: big-long-name}\n"
    pair(f, [endpoint(a, 100, 1, ["big-long-name"])], [endpoint(c, 100, 4, ["big"])],
         x_side={"listing": "2s", "model_ranking_file": ranking_file(f, ranking % "big-long-name")},
         y_side={"model_aliases": {"big-long-name": ["big"]}}, y_bin=y_bin)
    wait_for(lambda: "big" in listed(f), 20, "the peer's models listed")

    def told(what="already mean something here"):
        lines = [json.loads(line) for line in (f.dir / "olla.log").read_text().splitlines() if line.startswith("{")]
        return [e for e in lines if what in e["msg"]]

    wait_for(told, 10, "the warning")
    line = "'big-long-name': ['big-long-name', 'NAME-THERE']"
    f.check("the log says what to write", [line in e.get("fix", "") for e in told()] == [True], told())

    # What the log and the docs say, for the name itself and for tasks.
    f.proc.terminate()
    f.proc.wait(40)
    path = f.dir / "olla.yaml"
    config = json.loads(path.read_text())
    config["model_aliases"] = {"big-long-name": ["big-long-name", "big"]}
    path.write_text(json.dumps(config))
    ranking_file(f, ranking % "[big-long-name, big]")
    f.proc = f.spawn(f.proc.args, "olla")
    wait_for(lambda: {"a", "peer"} <= f.healthy() and {"big", "chat"} <= listed(f), 25, "the restart")
    time.sleep(2.5)  # the peer's report and the loaded models
    listed_too = [(e["level"], e["names"]) for e in told("aliases here list as well")]
    f.check("once that is done the log no longer asks for it", (len(told()), listed_too) == (1, [("INFO", "big-long-name")]), (told(), listed_too))
    f.check("nor takes the name for a mistake in the ranking", "lists a model alias" not in (f.dir / "olla.log").read_text())

    def ask(model):
        n = f"other name {time.monotonic()}"
        r = f.send([user(n)], model)
        return r.status, ran_on([a, c], n), r.model

    got = ask("big-long-name"), ask("chat")
    f.check("the host here comes first", got == ((200, "a", "big-long-name"),) * 2, got)
    f.send([user("hold a")], "big-long-name", stream=True)
    got = ask("big-long-name"), ask("chat")
    f.check("when it is full the peer answers by its own name", got == ((200, "c", "big"),) * 2, got)


def scenario_peers_other_name(f):
    other_name(f)


def scenario_peers_other_name_old(f):
    if f.old_peer:
        other_name(f, f.old_peer)
    else:
        f.check("an older peer has a model under another name", None, "needs --old-peer")


def scenario_peers_context(f):
    """A task promises a length that only one host behind a linked gateway has. No context_size is set anywhere."""
    near, small, large = (Saguaro(f, n, ["m"]) for n in ("near", "small", "large"))
    for host, size in ((near, 262144), (small, 262144), (large, 524288)):
        # None says what it advises, as before a model has been loaded for the first time.
        host.set(settle=False, capacity=True, context=size)
    hold = f.dir / "large.hold"
    tasks = "  coding: m\n"  # the sizes need no line of their own
    y = pair(f, [saguaro_endpoint(near, 100, 0, ["m"])],
             [saguaro_endpoint(small, 100, 0, ["m"]), saguaro_endpoint(large, 50, 0, ["m"], hold_files=[str(hold)])],
             x_side={"model_ranking_file": ranking_file(f, "ranking: [m]\ntasks:\n" + tasks)})

    def served():
        return [sum(n for path, n in get_json(host.port, "/_mock/stats")[1]["by_path"].items() if "completions" in path) for host in (near, small, large)]

    def ask(model, path=OPENAI):
        before = served()
        r = f.send([user(f"long {time.monotonic()}")], model, path=path, max_tokens=64, timeout=20)
        return r.status, r.endpoint, [now - was for now, was in zip(served(), before)]

    wait_for(lambda: "coding-512" in listed(f), 20, "the long task to be listed")
    f.check("a task is offered for what a host behind the peer declares", "coding-1024" not in listed(f), listed(f))
    f.check("the report says how long a request may be", fleet_report(y)[1]["m"].get("context") == 524288, fleet_report(y))
    for path in (OPENAI, ANTHROPIC):
        got = ask("coding-512", path)
        f.check(f"it gets the host that has the room ({path.split('/')[2]})", got == (200, "peer", [0, 0, 1]), got)
    got = ask("coding-256")
    f.check("a shorter one stays here", got == (200, "near", [1, 0, 0]), got)
    got = ask("coding-1024")
    f.check("one that nobody has is refused", got[0] == 404 and got[2] == [0, 0, 0], got)

    hold.touch()
    time.sleep(3)
    got = ask("coding-512"), ask("coding-512")
    f.check("while that host is held it goes to none that is too small", all(g[0] == 503 and g[2] == [0, 0, 0] for g in got), got)
    hold.unlink()
    wait_for(lambda: f.send([user("back")], "coding-512").status == 200, 20, "the host to be back")
    got = ask("coding-512")
    f.check("and comes back with it", got == (200, "peer", [0, 0, 1]), got)


def scenario_sized_chats(f):
    """The size after a task is the client's own limit, so it decides from a short first message on where a chat goes."""
    near, large, small = (Saguaro(f, n, ["m"], slots=4) for n in ("near", "large", "small"))
    for host, size in ((near, 262144), (large, 1048576), (small, 262144)):
        host.set(settle=False, capacity=True, context=size)
    hold = f.dir / "near.hold"
    pair(f, [saguaro_endpoint(near, 200, 0, ["m"], hold_files=[str(hold)]), saguaro_endpoint(large, 1, 0, ["m"])],
         [saguaro_endpoint(small, 100, 0, ["m"])], x_side={"model_ranking_file": ranking_file(f, "ranking: [m]\ntasks: {coding: m}\n")})
    wait_for(lambda: "coding-1024" in listed(f), 20, "the hosts to say what they have")
    busy = [f.send([user(f"fill {i}")], "coding-1024", stream=True) for i in range(2)]
    f.check("the large host is the busier one", [r.endpoint for r in busy] == ["large"] * 2, [r.endpoint for r in busy])

    def stays(name, first, turns=5):
        chat = Chat(f, f"short {name} {hold.exists()}", name)
        hosts, _, status = run_turns(chat, turns)
        f.check(f"{name} goes to {first} at once and stays" + (" while near is held" if hold.exists() else ""),
                hosts == [first] * turns and set(status) == {200}, (hosts, status))
        return chat

    for name, first in (("coding", "near"), ("coding-256", "near"), ("coding-384", "large"), ("coding-512", "large")):
        stays(name, first)
    hold.touch()
    time.sleep(3)
    for name, first in (("coding-256", "peer"), ("coding-384", "large"), ("coding-512", "large")):
        stays(name, first)
    f.close_streams()


def scenario_outgrown_chats(f):
    """A task without a size promises no length: its chats begin anywhere and move once they no longer fit."""
    near, large = Saguaro(f, "near", ["m"], slots=4), Saguaro(f, "large", ["m"], slots=4)
    for host, size in ((near, 16384), (large, 262144)):
        host.set(settle=False, capacity=True, context=size, strict_context=True)
    f.start_olla([saguaro_endpoint(near, 100, 0, ["m"]), saguaro_endpoint(large, 50, 0, ["m"])],
                 model_ranking_file=ranking_file(f, "ranking: [m]\ntasks: {coding: m}\n"))
    wait_for(lambda: "coding-256" in listed(f), 20, "the hosts to say what they have")

    def say(chat, text):
        chat.opening = text
        r = chat.say(max_tokens=100)
        return r.endpoint, r.status

    chat = Chat(f, "", "coding")
    got = [say(chat, "short") for _ in range(3)] + [say(chat, "many words here " * 1500) for _ in range(2)]
    f.check("a chat stays where it is while it fits", got == [("near", 200)] * 5, got)
    got = [say(chat, "many words here " * 1500)] + [say(chat, "short") for _ in range(3)]
    f.check("and goes on at a larger host once it does not", got == [("large", 200)] * 4, got)

    # Encoded data is taken for an image, which needs little, so only the host finds that this is too long.
    chat = Chat(f, "", "coding")
    got = say(chat, "short"), say(chat, "QUJD" * 20000)
    f.check("the same if only the host says that it is too long", got == (("near", 200), ("large", 200)), got)
    got = [say(chat, "short") for _ in range(3)]
    f.check("and it stays there", got == [("large", 200)] * 3, got)
    got = say(Chat(f, "", "coding"), "QUJD" * 300000)
    f.check("what fits nowhere gets the host's own answer", got[1] == 400, got)


def scenario_peers_context_silent(f):
    """One host behind the peer says how long a request may be, another does not. The context_size set for the peer stands for the second."""
    for name, size in (("without", None), ("with", 524288)):
        g = f.sibling(name)
        near, small, silent = Saguaro(g, "near", ["m"]), Saguaro(g, "small", ["m"]), Mock(g, "silent", ["m"], "m")
        for host in (near, small):
            host.set(settle=False, capacity=True, context=262144)
        y = pair(g, [saguaro_endpoint(near, 100, 0, ["m"])], [saguaro_endpoint(small, 100, 0, ["m"]), endpoint(silent, 50, 0, ["m"])],
                 x_side={"model_ranking_file": ranking_file(g, "ranking: [m]\ntasks:\n  coding-512: {at_least: m, context: 524288}\n"),
                         "peer": {"context_size": size} if size else {}})
        wait_for(lambda: fleet_report(y)[1].get("m", {}).get("context") == 262144, 20, "the report")
        said = fleet_report(y)[1]["m"]
        f.check(f"{name}: the report says that one does not say", said.get("context_open") is True, said)
        time.sleep(2.5)
        text = f"long {name} {time.monotonic()}"
        r = g.send([user(text)], "coding-512", timeout=20)
        got = r.status, r.endpoint, ran_on((near, small, silent), text)
        f.check(f"{name} a context_size for the peer", got == ((200, "peer", "silent") if size else (404, None, None)), (got, r.body))
        if size:
            silent.stop()
            wait_for(lambda: "silent" not in y.healthy(), 20, "the silent host to be down")
            time.sleep(1)
            r = g.send([user("later")], "coding-512", timeout=20)
            f.check("while that host is down the client may try again", r.status == 503 and b"context_unavailable" not in r.body, (r.status, r.body))


def scenario_peers_context_older(f):
    """An older gateway says nothing about lengths. The context_size that is set for it counts, as ever."""
    if not f.old_peer:
        f.check("with an older version (--old-peer)", None)
        return
    for name, size in (("without", None), ("with", 524288)):
        g = f.sibling(name)
        near, large = Saguaro(g, "near", ["m"]), Saguaro(g, "large", ["m"])
        near.set(settle=False, capacity=True, context=262144)
        large.set(settle=False, capacity=True, context=524288)
        y = pair(g, [saguaro_endpoint(near, 100, 0, ["m"])], [saguaro_endpoint(large, 100, 0, ["m"])], y_bin=f.old_peer,
                 x_side={"model_ranking_file": ranking_file(g, "ranking: [m]\ntasks:\n  coding-512: {at_least: m, context: 524288}\n"),
                         "peer": {"context_size": size} if size else {}})
        if "context" in fleet_report(y)[1].get("m", {}):
            f.check("an older one that does not know of it (--old-peer)", None)
            return
        time.sleep(2.5)
        r = g.send([user("long")], "coding-512", timeout=20)
        want = (200, "peer") if size else (503, None)
        f.check(f"{name} a context_size for it", (r.status, r.endpoint) == want, (r.status, r.endpoint, r.body))


def scenario_peers_rank_hosts(f):
    """With a peer configured, a client's limit still holds at hosts that know only the older
    names of a rank, and an endpoint's own headers come before all of them."""
    far, plain, fixed = Mock(f, "far", ["far"], "far"), Mock(f, "plain", ["m"], "m"), Mock(f, "fixed", ["n"], "n")
    y, port = f.sibling("y"), free_port()
    y.start_olla([endpoint(far, 100, 0, ["far"])], port=port)
    keys = {n: f"{n}-olla-key-0123456789" for n in ("low", "free", "usual")}
    chain = {n: {"shared": True} for n in ("peer", "plain", "fixed")}
    f.start_olla([{"name": "peer", "url": f"http://127.0.0.1:{port}", "peer": True, "priority": 50, "check_interval": "2s", "check_timeout": "1s", "_models": ["far"]},
                  endpoint(plain, 100, 0, ["m"]), endpoint(fixed, 100, 0, ["n"], headers={"X-Saguaro-Priority": "low"})], key=keys["free"],
                 clients=[{"name": "low", "key": keys["low"], "keychain": chain, "max_rank": 2}, {"name": "free", "key": keys["free"], "keychain": chain, "max_rank": 9},
                          {"name": "usual", "key": keys["usual"], "keychain": chain}])
    names = {"low": 1, "normal": 5, "high": 9}

    def said(mock, who, model, headers, body, path):
        """Every rank that the host was told, by the name it was told under."""
        r = f.send([user(f"rank {time.monotonic()}")], model, headers={**bearer(keys[who]), **headers}, path=path, **body)
        got = mock.last_request()
        told = {k: v[0] for k, v in got["headers"].items() if k.replace("_", "-").lower() in ("x-saguaro-rank", "x-saguaro-priority", "x-priority-rank")}
        told |= {k: v for k, v in got["body"].items() if k.lower() in ("rank", "priority")}
        return r.status, told

    claims = [
        ("nothing", {}, {}), ("the body's priority", {}, {"priority": "high"}), ("the body's number", {}, {"priority": 9}), ("the body's rank", {}, {"rank": 9, "Rank": 9}),
        ("the word", {"X-Saguaro-Priority": "high"}, {}), ("the rank header", {"X-Saguaro-Rank": "9"}, {}), ("the older header", {"X-Priority-Rank": "9"}, {}),
        ("all of them", {"X-Saguaro-Priority": "high", "X-Saguaro-Rank": "9", "X-Priority-Rank": "9", "X_Saguaro_Rank": "9"}, {"priority": "high", "rank": 9}),
    ]
    for path in (OPENAI, ANTHROPIC):
        for label, headers, body in claims:
            status, told = said(plain, "low", "m", headers, body, path)
            f.check(f"{path}: {label} stays within the limit", status == 200 and "X-Saguaro-Priority" in told and all(int(names.get(v, v)) <= 2 for v in told.values()), (status, told))
            for who in keys:
                got = said(fixed, who, "n", headers, body, path)
                f.check(f"{path}: {label} of {who} gives way to the endpoint's header", got == (200, {"X-Saguaro-Priority": "low"}), got)
    got = said(plain, "free", "m", {"X-Saguaro-Priority": "high"}, {"priority": "high"}, OPENAI)
    f.check("with a limit of 9 nothing is lowered", got == (200, {"X-Saguaro-Priority": "high", "X-Saguaro-Rank": "9", "priority": "high"}), got)
    got = said(plain, "usual", "m", {"X-Saguaro-Priority": "high"}, {"priority": "high"}, OPENAI)
    f.check("without a max_rank it is 5", got == (200, {"X-Saguaro-Priority": "normal", "X-Saguaro-Rank": "5", "priority": "normal"}), got)
    got = said(plain, "usual", "m", {}, {}, OPENAI)
    f.check("and who claims nothing says nothing", got == (200, {}), got)


def scenario_overtake(f):
    """More important requests go to a full host, which lets less important ones wait."""
    a, old = Saguaro(f, "a", ["m"], 2), Saguaro(f, "old", ["o"], 1)
    a.set(settle=False, capacity=True, extra={"priority_range": [0, 9]})
    f.start_olla([saguaro_endpoint(a, 100, 0, ["m"]), saguaro_endpoint(old, 90, 0, ["o"])], proxy={"queue": {**QUEUE, "max_wait": "1s"}})

    def ask(rank, model="m", stream=True):
        return f.send([user(f"overtake {time.monotonic()}")], model, stream=stream, headers={"X-Saguaro-Rank": str(rank)})

    got = [ask(r).status for r in (2, 2, 2, 8, 8, 8)]
    f.check("as many go ahead as there are lower ones", got == [200, 200, 503, 200, 200, 503], got)
    cap = get_json(a.port, "/capacity")[1]
    f.check("the host has two waiting", (cap["slots"]["busy"], cap.get("paused")) == (2, 2), cap)
    time.sleep(2.5)
    got = ask(8).status, ask(9).status
    f.check("its report changes nothing about that", got == (503, 200), got)
    got = ask(5, "o").status, ask(7, "o").status, ask(8, "o").status, ask(9, "o").status
    f.check("an older host only knows urgent requests", got == (200, 503, 200, 503), got)

    f.close_streams()
    time.sleep(2.5)
    a.post("/_mock/behaviour", {"mode": "slow", "latency_ms": 3000}, settle=False)
    whole = [Later(f, [user(f"in one piece {n}")], stream=False, headers={"X-Saguaro-Rank": "2"}) for n in range(2)]
    time.sleep(0.5)
    got = ask(8).status
    f.check("answers that are not streamed are not made to pause", got == 503, got)
    a.post("/_mock/behaviour", {"mode": "ok"}, settle=False)
    for w in whole:
        w.thread.join(30)

    f.close_streams()
    a.set(settle=False, capacity=True, advised_slots=1, extra={"priority_range": [0, 9]})

    def load_of_a():
        return next(e for e in get_json(f.port, "/internal/stats/queue")[1]["endpoints"] if e["name"] == "a")
    # The mock was slow to answer health checks too, so it may only come back now.
    wait_for(lambda: "a" in f.healthy() and [load_of_a().get(k) for k in ("max_active", "running", "others")] == [1, 0, 0],
             30, "the host's new limit")
    got = [ask(r).status for r in (2, 8, 9)]
    f.check("nobody goes ahead where a slot is left that is not advised", got == [200, 503, 503], got)


def scenario_overtake_waited(f):
    """Waiting raises a rank up to 6. Whoever has waited for long keeps no 7 to 9 from going ahead on a full host."""
    a = Saguaro(f, "a", ["m"], 2)
    a.set(settle=False, capacity=True, extra={"priority_range": [0, 9]})
    f.start_olla([saguaro_endpoint(a, 100, 0, ["m"])], proxy={"queue": {**QUEUE, "age_step": "200ms", "max_wait": "40s"}})

    def ask(rank):
        return Later(f, [user(f"waited {time.monotonic()}")], headers={"X-Saguaro-Rank": str(rank)}, timeout=60)

    got = [ask(5).result() for _ in range(2)]
    f.check("normal work fills the host", got == [("a", 200)] * 2, got)
    aged = ask(2)
    f.check("one of rank 2 waits", aged.waits(3))  # for long enough to rise by 15 ranks
    six = ask(6)
    f.check("a new 6 stays behind it", six.waits(1))
    eight = ask(8)
    got = eight.result(3), eight.reply and eight.reply.headers.get("X-Olla-Queue-Time")
    f.check("a new 8 goes ahead at once", got == (("a", 200), None), got)
    got = ask(7).result(3)
    f.check("and a new 7 as well", got == ("a", 200), got)
    f.check("the others still wait", aged.waits(0.3) and six.waits(0.3))
    f.close_streams()
    got = aged.result(15), six.result(15)
    f.check("they have their turn when places become free", got == (("a", 200), ("a", 200)), got)


def scenario_overtake_others(f):
    """A host is full with what another gateway and its users sent there. More important requests go ahead all the same."""
    s, low = Saguaro(f, "s", ["m"], 2), Saguaro(f, "low", ["m"], 1)
    for host in (s, low):
        host.set(settle=False, capacity=True, request_state="real", extra={"priority_range": [0, 9]})
    queue = {"queue": {**QUEUE, "max_wait": "1s"}}
    other = f.sibling("other")
    other.start_olla([saguaro_endpoint(s, 100, 0, ["m"])], proxy=queue)
    f.start_olla([saguaro_endpoint(s, 100, 0, ["m"]), saguaro_endpoint(low, 50, 0, ["m"])], proxy=queue)

    def ask(side, rank):
        return side.send([user(f"others {time.monotonic()}")], "m", stream=True, headers={"X-Saguaro-Rank": str(rank)})

    def told():
        return fleet_report(f)[1]["m"].get("overtake")

    agents = [ask(other, 2) for _ in range(2)]
    f.check("the other gateway has filled the host", [r.status for r in agents] == [200, 200], [r.status for r in agents])
    wait_for(lambda: get_json(f.port, "/internal/stats/queue")[1]["endpoints"][1].get("others") == 2, 10, "the other gateway's requests to be seen")
    time.sleep(0.5)
    r = ask(f, 9)
    f.check("a free place comes first, on a host of lower priority too", (r.endpoint, r.status) == ("low", 200), host_and_status(r))
    f.check("a linked gateway is told that two may go ahead", told() == [0, 0, 0] + [2] * 7, told())
    got = [host_and_status(ask(f, rank)) for rank in (2, 5, 9, 5)]
    f.check("then as many go ahead as make way, and no more", [g[1] for g in got] == [503, 200, 200, 503] and {g[0] for g in got[1:3]} == {"s"}, got)
    capacity = get_json(s.port, "/capacity")[1]
    f.check("the other's wait in the host", (capacity["slots"]["busy"], capacity["paused"]) == (2, 2), capacity)
    time.sleep(2.5)
    got = ask(f, 5).status, told()
    f.check("the host's next report changes nothing about that", got == (503, [0] * 6 + [1] * 4), got)


def scenario_voice_first(f):
    """Agents have filled the host that a voice assistant prefers. It goes ahead there, although a linked gateway has free places."""
    a, b = Saguaro(f, "a", ["m"], 2), Saguaro(f, "b", ["m"], 4)
    for host in (a, b):
        host.set(settle=False, capacity=True, request_state="real", extra={"priority_range": [0, 9]})
    other = f.sibling("other")
    queue = {"queue": {**QUEUE, "max_wait": "1s"}}
    other.start_olla([saguaro_endpoint(a, 100, 0, ["m"])], proxy=queue)
    tasks = "".join(f"  {name}: {{at_least: m, rank: {rank}{hosts}}}\n" for name, rank, hosts in (
        ("voice", 9, ", prefer_hosts: [a, peer]"), ("plain", 9, ""), ("agents", 5, ", prefer_hosts: [a, peer]")))
    pair(f, [saguaro_endpoint(a, 100, 0, ["m"])], [saguaro_endpoint(b, 100, 0, ["m"])],
         x_side={"model_ranking_file": ranking_file(f, "ranking: [m]\ntasks:\n" + tasks), "proxy": queue}, y_side={"proxy": queue})

    def ask(side, model, **headers):
        return side.send([user(f"voice {time.monotonic()}")], model, stream=True, headers={k.replace("_", "-"): v for k, v in headers.items()})

    got = [ask(other, "m", X_Saguaro_Rank="2").status for _ in range(2)]
    f.check("another gateway's agents fill the host", got == [200, 200], got)
    wait_for(lambda: next(e for e in get_json(f.port, "/internal/stats/queue")[1]["endpoints"] if e["name"] == "a").get("others") == 2, 10, "them to be seen")
    time.sleep(0.5)
    got = [host_and_status(ask(f, model)) for model in ("plain", "agents", "voice", "voice", "voice")]
    f.check("only the urgent task with a list goes ahead, as often as there is one to pause", got == [("peer", 200)] * 2 + [("a", 200)] * 2 + [("peer", 200)], got)
    capacity = get_json(a.port, "/capacity")[1]
    f.check("the agents wait in the host", (capacity["slots"]["busy"], capacity["paused"]) == (2, 2), capacity)


def scenario_voice_rank_limit(f):
    """The preferred host gives the gateway's key a lower rank than it asks for. Then it does not count on going ahead there."""
    a, b = Saguaro(f, "a", ["m"], 1), Mock(f, "b", ["m"], "m")
    a.set(settle=False, capacity=True, request_state="real", rank_ceiling=5, extra={"priority_range": [0, 9]})
    queue = {"queue": {**QUEUE, "max_wait": "1s"}}
    other = f.sibling("other")
    other.start_olla([saguaro_endpoint(a, 100, 0, ["m"])], proxy=queue)
    f.start_olla([saguaro_endpoint(a, 100, 0, ["m"]), endpoint(b, 50, 4, ["m"])], proxy=queue,
                 model_ranking_file=ranking_file(f, "ranking: [m]\ntasks:\n  voice: {at_least: m, rank: 9, prefer_hosts: [a]}\n"))

    def voice():
        return host_and_status(f.send([user(f"limit {time.monotonic()}")], "voice"))

    def warnings():
        return [e for line in (f.dir / "olla.log").read_text().splitlines() if "lower rank than they ask for" in line and (e := json.loads(line))]

    def others():
        return next(e for e in get_json(f.port, "/internal/stats/queue")[1]["endpoints"] if e["name"] == "a").get("others")

    f.check("the first one goes to the free host", voice() == ("a", 200))
    wait_for(warnings, 10, "the warning")
    said = [(w.get("endpoint"), w.get("sent_rank"), w.get("used_rank")) for w in warnings()]
    f.check("the log says what the host makes of the rank", said == [("a", 9, 5)], warnings())
    agent = other.send([user("agent")], "m", stream=True, headers={"X-Saguaro-Rank": "5"})
    f.check("an agent of that rank fills the host", agent.status == 200, agent.status)
    wait_for(lambda: others() == 1, 10, "it to be seen")
    time.sleep(0.5)
    got = voice()
    f.check("so the next one takes the free place elsewhere", got == ("b", 200), got)
    agent.close()
    wait_for(lambda: not others(), 10, "it to be gone")
    f.check("another request adds no second warning", voice() == ("a", 200))
    time.sleep(2.5)
    f.check("and it stays at one", len(warnings()) == 1, warnings())

    a.set(settle=False, rank_ceiling=9)
    f.check("the key may have the full rank now", voice() == ("a", 200))
    time.sleep(2.5)
    agent = other.send([user("agent")], "m", stream=True, headers={"X-Saguaro-Rank": "5"})
    wait_for(lambda: others() == 1, 10, "the agent to be seen")
    time.sleep(0.5)
    r = f.send([user("ahead")], "voice", stream=True)
    f.check("which is noticed, and it goes ahead", host_and_status(r) == ("a", 200), host_and_status(r))
    r.close()
    agent.close()


def scenario_saguaro_line(f):
    """A host that takes more requests than it has places says which of them waits."""
    s = Saguaro(f, "s", ["m"], 1)
    s.set(settle=False, capacity=True, request_state="real")
    f.start_olla([saguaro_endpoint(s, 100, 0, ["m"])], proxy={"queue": {**QUEUE, "max_wait": "1s"}})

    def live():
        # Without a host it still waits for a place here, which is called "waiting" too.
        return sorted(r["state"] for r in get_json(f.port, "/internal/stats/requests")[1]["live"] if r.get("host"))

    def becomes(label, want):
        try:
            wait_for(lambda: live() == want, 8, label)
        except TimeoutError:  # the check says what it was
            pass
        f.check(label, live() == want, live())

    low = f.send([user("low")], "m", stream=True, headers={"X-Saguaro-Rank": "2"})
    high = f.send([user("high")], "m", stream=True, headers={"X-Saguaro-Rank": "8"})
    f.check("both are taken", (low.status, high.status) == (200, 200), (low.status, high.status))
    becomes("the lower one is paused", ["paused", "writing"])
    high.close()
    becomes("and goes on when the other has ended", ["writing"])
    f.check("the host has one left", get_json(s.port, "/capacity")[1]["paused"] == 0)
    low.close()
    # Taken by somebody else before the gateway's next look at the host.
    s.set(settle=False, busy=1)
    late = Later(f, [user("in the host's line")], model="m")
    becomes("one that found the place taken waits at the host", ["waiting"])
    s.set(settle=False, busy=0)
    f.check("and is answered there", late.result() == ("s", 200), late.result(0))


def scenario_peers_overtake(f):
    a, s = Mock(f, "a", ["m"], "m"), Saguaro(f, "s", ["far"], 1)
    s.set(settle=False, capacity=True, extra={"priority_range": [0, 9]})
    key, away, back = "alice-at-x-0123456789", "alice-at-y-0123456789", "y-at-x-0123456789"
    queue = {"queue": {**QUEUE, "max_wait": "1s"}}
    y = pair(f, [endpoint(a, 100, 2, ["m"])], [saguaro_endpoint(s, 100, 0, ["far"])],
             x_side={"proxy": queue, "peer_key": away, "clients": [{"name": "alice", "key": key, "keychain": {"peer": {"key": away}}},
                                                                   {"name": "y", "key": back, "keychain": {"a": {"shared": True}}}]},
             y_side={"proxy": queue, "peer_key": back, "clients": [{"name": "x", "key": away, "keychain": {"s": {"shared": True}}, "max_rank": 5},
                                                                   {"name": "local", "key": key, "keychain": {"s": {"shared": True}}}]})
    wait_for(lambda: "far" in listed(f, key), 20, "models listed across peers")

    def ask(side, rank):
        return side.send([user(f"peer {time.monotonic()}")], "far", stream=True, headers={**bearer(key), "X-Saguaro-Rank": str(rank)})

    low = ask(y, 2)
    time.sleep(2.5)
    places = fleet_report(y, away)[1]["far"].get("overtake")
    f.check("the report says who would get a place", places == [0, 0, 0] + [1] * 7, places)
    r = ask(f, 8)
    f.check("a higher rank from a peer goes ahead at once", (r.endpoint, r.status) == ("peer", 200) and r.headers.get("X-Olla-Queue-Time") is None, host_and_status(r))
    f.close_streams()
    time.sleep(2.5)
    ask(y, 5)
    time.sleep(2.5)
    places, r = fleet_report(y, away)[1]["far"].get("overtake"), ask(f, 8)
    f.check("not ahead of what equals its limit there", places is None and r.status == 503, (places, r.status))


def scenario_peers_changes(f):
    """Two Ollas tell each other of changes at once, and share their places under load."""
    fast = {"tps": 40, "chunks": 12}
    a, b = Mock(f, "a", ["m"], "m", **fast), Mock(f, "b", ["m"], "m", **fast)
    only_b = Mock(f, "c", ["n"], "n")
    queue = {"proxy": {"queue": {**QUEUE, "max_wait": "60s"}}}
    y = pair(f, [endpoint(a, 100, 2, ["m"])], [endpoint(b, 100, 2, ["m"]), endpoint(only_b, 90, 1, ["n"])], x_side=queue, y_side=queue)
    wait_for(lambda: "n" in listed(f), 20, "models listed across peers")
    time.sleep(2.5)

    first = get_json(y.port, "/olla/fleet")[1]["revision"]
    start = time.monotonic()
    again = get_json(y.port, f"/olla/fleet?wait=1s&after={first}")[1]
    took = time.monotonic() - start
    f.check("a report waits for a change", again["revision"] == first and 0.9 < took < 2 and again["held_ms"] >= 900, (took, again.get("held_ms")))

    hold = y.send([user("holds n")], "n", stream=True)
    waiting = Later(f, [user("wants n")], model="n")
    f.check("a request waits for the peer's only place", waiting.waits(3), waiting.result(0))
    freed = time.monotonic()
    hold.close()
    waiting.thread.join(5)
    took = time.monotonic() - freed
    f.check("and has it within half a second", waiting.result()[1] == 200 and took < 0.5, (took, waiting.result()))
    f.close_streams()

    for round in range(3):
        burst = [Later(side, [user(f"burst {round} {i} {side.port}")]) for i in range(20) for side in (f, y)]
        got = [b.result(60) for b in burst]
        for b_ in burst:
            b_.reply and b_.reply.drain()
        f.check(f"burst {round}: all 40 are answered", {s for _, s in got} == {200}, [g for g in got if g[1] != 200])
    peaks = a.stats()["peak_in_flight"], b.stats()["peak_in_flight"]
    f.check("and never more than two on a host", peaks == (2, 2), peaks)

    silent = socket.create_connection(("127.0.0.1", y.port))  # as a browser keeps one ready
    time.sleep(0.2)
    y.proc.send_signal(signal.SIGTERM)
    start = time.monotonic()
    y.proc.wait(40)
    took = time.monotonic() - start
    f.check("neither an open wait nor a silent connection holds up a shutdown", took < 3, f"{took:.1f}s")
    silent.close()


class CuttingProxy:
    """A reverse proxy that gives up when nothing comes from behind it for so many seconds,
    as nginx does with its proxy_read_timeout."""

    def __init__(self, target, limit):
        self.target, self.limit, self.cuts = target, limit, 0
        self.server = socket.create_server(("127.0.0.1", 0))
        self.port = self.server.getsockname()[1]
        threading.Thread(target=self.accept, daemon=True).start()

    def accept(self):
        while True:
            client, _ = self.server.accept()
            threading.Thread(target=self.relay, args=(client,), daemon=True).start()

    def relay(self, client):
        asked = None  # when a request went on that has no answer yet
        with client, contextlib.suppress(OSError), socket.create_connection(("127.0.0.1", self.target)) as behind:
            while True:
                left = 60 if asked is None else max(0, asked + self.limit - time.monotonic())
                ready, _, _ = select.select([client, behind], [], [], left)
                if not ready and asked is not None:
                    self.cuts += 1
                    client.sendall(b"HTTP/1.1 504 Gateway Time-out\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
                    return
                for side in ready:
                    data = side.recv(65536)
                    if not data:
                        return
                    (behind if side is client else client).sendall(data)
                    asked = time.monotonic() if side is client else None


class Tunnel:
    """A tunnel to a host that can break and come back, while the host itself goes on."""

    def __init__(self, target):
        self.target, self.port, self.sides = target, free_port(), []
        self.restore()

    def restore(self):
        self.server = socket.create_server(("127.0.0.1", self.port))
        threading.Thread(target=self.accept, args=(self.server,), daemon=True).start()

    def cut(self):
        """Closes the port and all connections."""
        for side in (self.server, *self.sides):
            with contextlib.suppress(OSError):
                side.shutdown(socket.SHUT_RDWR)
        self.server.close()
        self.sides.clear()

    def accept(self, server):
        with contextlib.suppress(OSError):
            while True:
                client, _ = server.accept()
                behind = socket.create_connection(("127.0.0.1", self.target))
                self.sides += [client, behind]
                for source, sink in ((client, behind), (behind, client)):
                    threading.Thread(target=self.relay, args=(source, sink), daemon=True).start()

    @staticmethod
    def relay(source, sink):
        with contextlib.suppress(OSError):
            while data := source.recv(65536):
                sink.sendall(data)
            sink.shutdown(socket.SHUT_WR)


RANK = {n: {"X-Priority-Rank": str(n)} for n in (1, 2, 5)}


def held_pair(f, max_wait="120s", places=2, chunks=200, **kw):
    """The own host of the first Olla is held, and that of the second full of rank 2 work."""
    a, c = Mock(f, "a", ["m"], "m"), Mock(f, "c", ["m"], "m", chunks=chunks)
    hold = f.dir / "a.hold"
    queue = {"proxy": {"queue": {**QUEUE, "max_wait": max_wait}}}
    y = pair(f, [endpoint(a, 100, 2, ["m"], hold_files=[str(hold)])], [endpoint(c, 100, places, ["m"])], x_side=queue, y_side=queue, **kw)
    hold.touch()  # not before, or it would not look healthy to the other
    time.sleep(2.5)
    held = [y.send([user(f"agent {i}")], stream=True, headers=RANK[2]) for i in range(places)]
    f.check("the second Olla is full", [host_and_status(r) for r in held] == [("c", 200)] * places, held)
    return y, c, hold, held


def scenario_peers_wait(f):
    """A request without a place at its own Olla waits in the peer's queue, by its rank."""
    y, c, hold, held = held_pair(f)
    waiting = lambda: (queue_stats(f)["waiting"], queue_stats(y)["waiting"])
    agents = [Later(y, [user(f"more agents {i}")], headers=RANK[2]) for i in range(2)]
    wait_for(lambda: waiting() == (0, 2), 5, "agents to wait")
    low = Later(f, [user("rank 1")], headers=RANK[1])
    wait_for(lambda: waiting() == (1, 3), 5, "rank 1 to wait at both")
    mine = Later(f, [user("rank 5")], headers=RANK[5])
    wait_for(lambda: waiting() == (2, 4), 5, "rank 5 to wait at both")
    load = queue_stats(f)
    f.check("it waits at both, and runs at neither", load["clients"][0]["running"] == 0
            and next(e for e in load["endpoints"] if e["name"] == "peer")["running"] == 0, load)
    time.sleep(1)
    states = [r["state"] for r in get_json(f.port, "/internal/stats/requests")[1]["live"]]
    f.check("its state is shown as waiting", states == ["waiting"] * 2, states)
    freed = time.monotonic()
    held[0].close()
    mine.thread.join(5)
    took = time.monotonic() - freed
    f.check("the next place there is for the higher rank", mine.result(0) == ("peer", 200) and took < 1, (took, mine.result(0)))
    f.check("and it says how long it waited", int((mine.reply.headers.get("X-Olla-Queue-Time") or "0ms")[:-2]) >= 1000, dict(mine.reply.headers))
    f.check("nobody else got one", all(r.waits(0.3) for r in (*agents, low)))
    mine.reply.close()
    held[1].close()
    f.check("then come those of rank 2", [r.result(5) for r in agents] == [("c", 200)] * 2)
    f.check("and rank 1 stands behind them", low.waits(1))
    agents[0].reply.close()
    f.check("until it has its turn", low.result(5) == ("peer", 200), low.result(0))
    low.reply.close()
    wait_for(lambda: c.stats()["in_flight"] == 1, 5, "one place to be free")

    held = [agents[1].reply, y.send([user("agent")], stream=True, headers=RANK[2])]
    agents = [Later(y, [user(f"behind {i}")], headers=RANK[2]) for i in range(2)]
    wait_for(lambda: waiting() == (0, 2), 5, "agents to wait")
    # A place that f still takes for free would be tried first, and that one then joins the line
    # of the others there as one more.
    wait_for(lambda: get_json(f.port, "/olla/places?model=m")[1]["places_total"] == 0, 5, "the first Olla to hear that the second is full")
    four = [Later(f, [user(f"four {i}")], headers=RANK[5]) for i in range(4)]
    wait_for(lambda: waiting() == (4, 4), 5, "four to wait", waiting)
    f.check("one waits there for each of its places, the others here", queue_stats(y)["waiting"] == 4)
    for r in held:
        r.close()
    wait_for(lambda: waiting() == (2, 4), 5, "two to begin", waiting)
    f.check("four at once: two begin, before the agents", sum(r.reply is not None for r in four) == 2 and all(r.reply is None for r in agents))
    for r in [r for r in four if r.reply]:
        r.reply.close()
    f.check("and then the others", [r.result(5) for r in four] == [("peer", 200)] * 4, [r.result(0) for r in four])

    conn = http.client.HTTPConnection("127.0.0.1", f.port)
    sent = datetime.datetime.now(datetime.timezone.utc)
    conn.request("POST", OPENAI, json.dumps({"model": "m", "messages": [user("leaves")]}), {"Content-Type": "application/json", **RANK[5]})
    wait_for(lambda: waiting() == (1, 3), 5, "it to wait")
    conn.close()
    took = wait_for(lambda: waiting() == (0, 2), 5, "both to forget it")
    f.check("a client that leaves gives up both turns at once", took < 1.5, took)
    counts = [(s["refused"], s["given_up"]) for s in (queue_stats(f), queue_stats(y))]
    f.check("and is counted where it came from only", counts == [(0, 1), (0, 0)], counts)

    gone = [r["total_s"] for r in get_json(f.port, "/internal/stats/requests")[1]["recent"]
            if datetime.datetime.fromisoformat(r["started"]) >= sent]
    f.check("and is not recorded, since no host had it", not gone, gone)

    r = y.send([user("asks for no wait")], headers={"Via": "1.1 olla/v0.9", **RANK[5]})
    f.check("an older Olla's request is refused at once", (r.status, r.headers.get("Retry-After"), r.headers.get("X-Olla-Unserved")) == (503, "2", "true"), dict(r.headers))
    r = f.send([user("forged")], headers={"Via": "1.1 olla/v0.9", "X-Olla-Peer-Wait": "2s; id=x", **RANK[5]})
    f.check("nothing goes on to a third", r.status == 503 and ran_on([c], "forged") is None, r.status)

    for r in agents:
        r.reply and r.reply.close()
    f.close_streams()
    for r in four:
        r.reply.close()
    wait_for(lambda: all(r.reply for r in agents), 5, "the agents to begin")
    back = Later(f, [user("own host is back")], headers=RANK[5])
    wait_for(lambda: waiting() == (1, 1), 5, "it to wait")
    time.sleep(1)
    hold.unlink()
    returned = time.monotonic()
    got = back.result(25)
    f.check("a free host here takes it back at once", got == ("a", 200) and time.monotonic() - returned < 2, (got, time.monotonic() - returned))
    f.send([user("fill a")], stream=True, headers=RANK[5])
    first = Later(f, [user("own host is full")], headers=RANK[5])
    wait_for(lambda: waiting() == (1, 1), 5, "the first to wait there")
    second = Later(f, [user("own host is still full")], headers=RANK[5])
    wait_for(lambda: waiting() == (2, 2), 5, "both to wait there")
    back.reply.close()
    f.check("when the own host is full, its next place is for the first of them", wait_for(lambda: first.reply or second.reply, 3, "it") < 2
            and (first.result(0), second.reply) == (("a", 200), None), (first.result(0), second.result(0)))
    recent = [r for r in get_json(f.port, "/internal/stats/requests")[1]["recent"]]
    ys = [r for r in get_json(y.port, "/internal/stats/requests")[1]["recent"]]
    f.check("each Olla records a request once, however often it was handed over", len({r["id"] for r in recent}) == len(recent) and len({r["id"] for r in ys}) == len(ys)
            and [(r["attempts"], r["wait_s"] > 1) for r in recent if r["host"] == "a"] == [(1, True)], recent)


def scenario_peers_wait_return(f):
    """The big host here is held for a while, with a small peer that is soon full, and comes back."""
    olds = {"new": None, "older": f.old_peer}
    for name, y_bin in olds.items():
        if name == "older" and not y_bin:
            f.check("with an older peer (--old-peer)", None)
            continue
        g = f.sibling(name)
        a, c = (Mock(g, host, ["m"], "m", tps=10, chunks=20) for host in "ac")  # two seconds each
        hold = g.dir / "a.hold"
        queue = {"proxy": {"queue": {**QUEUE, "max_wait": "60s"}}}
        y = pair(g, [endpoint(a, 100, 6, ["m"], hold_files=[str(hold)])], [endpoint(c, 100, 2, ["m"])], x_side=queue, y_side=queue, y_bin=y_bin)
        served = lambda: sum(n for m in (a, c) for path, n in get_json(m.port, "/_mock/stats")[1]["by_path"].items() if "completions" in path)
        chats, line, idle, back = [], [], 0, None
        begun = time.monotonic()
        while (now := time.monotonic() - begun) < 40:
            if len(chats) < 45 and now >= 0.4 * len(chats):
                n = len(chats)
                chats.append(Later(g, [user(f"chat {n}")], headers=RANK[5 if n % 15 == 14 else 2], timeout=70))
                chats[-1].rank = 5 if n % 15 == 14 else 2
            if back is None and now >= 2 and not hold.exists():
                hold.touch()
            if back is None and now >= 14:
                hold.unlink()
                back = time.monotonic()
                left = [r for r in chats if r.thread.is_alive()]
            waiting = [r for r in chats if r.thread.is_alive()]
            if hold.exists():
                line.append(queue_stats(y)["waiting"])
            elif back and time.monotonic() - back > 1 and len(waiting) > 1:
                idle += max(0, 6 - a.stats()["in_flight"]) * 0.1
            if back and not waiting and len(chats) == 45:
                break
            time.sleep(0.1)
        got = [r.result(1) for r in chats]
        f.check(f"{name} peer: every chat is answered", all(status == 200 for _, status in got), got)
        for r in chats:
            r.reply and r.reply.drain()
        f.check(f"{name} peer: and by one host only", served() == 45, served())
        begins = lambda r: r.start + r.took
        after = sorted(begins(r) - back for r in left)
        print(f"      {name} peer: {len(left)} waited when the host came back, the last began {after[-1]:.1f} s later; "
              f"longest wait {max(r.took for r in chats):.1f} s, mean {sum(r.took for r in chats) / len(chats):.1f} s; "
              f"places left idle for {idle:.1f} s in all; at most {max(line)} in line at the peer")
        f.check(f"{name} peer: no more stand in line there than it has places for soon", max(line) <= (3 if name == "new" else 4), line)
        soon = 1.5 if name == "new" else 6.5
        f.check(f"{name} peer: the places of the host that is back are taken", after[5] < soon and idle < (3 if name == "new" else 9), (after, idle))
        same = sorted((r for r in left if r.rank == 2), key=lambda r: r.start)
        # The order is not strict. A place at the peer goes to whoever stands in its line already, and
        # a request that is asked back before it has got there is asked for again after 50 ms, then
        # less and less often, up to every 32 s (longestRecallPause).
        # At an older peer, which cannot be asked, it stands for 5 seconds (hostsPeerWait). After that
        # it is the first of its rank here, and gets a place within the two seconds that a chat takes.
        # The rest is for a tick of the queue (admissionTick), the way there and back, and a busy machine.
        behind = (1 if name == "new" else 5) + 2 + 0.25 + 0.5
        lags = [max([begins(r) - begins(later) for later in same[i + 1:]], default=0) for i, r in enumerate(same)]
        print(f"      {name} peer: at most {max(lags):.2f} s behind a younger one of its rank, {behind} allowed")
        f.check(f"{name} peer: none of a rank begins long after a younger one", max(lags) <= behind, [round(begins(r) - back, 1) for r in same])
        first = [r for r in left if r.rank == 5]
        f.check(f"{name} peer: and a higher rank goes first", all(begins(r) - max(back, r.start) < soon for r in first), [r.took for r in first])
        g.shutdown()


def scenario_peers_wait_limits(f):
    """Requests that wait at the peer come back to it again and again, which counts for its request limits."""
    default = {"global_requests_per_minute": 1000, "per_ip_requests_per_minute": 100, "burst_size": 50}
    # How many go to the peer before it says that it is full is chance. Two are certain within the
    # first seconds, the one that holds its place and one in line, and the latter comes back after 20.
    for name, limits in {"default": default, "tight": {**default, "per_ip_requests_per_minute": 2, "burst_size": 2}}.items():
        g = f.sibling(name)
        a, c = (Mock(g, host, ["m"], "m", chunks=200) for host in "ac")
        queue = {"proxy": {"queue": {**QUEUE, "max_wait": "120s"}}}
        y = pair(g, [endpoint(a, 100, 1, ["m"])], [endpoint(c, 100, 1, ["m"])], x_side=queue, y_side={**queue, "server": {"rate_limits": limits}})
        held = [side.send([user("agent")], stream=True, headers=RANK[2]) for side in (y, g)]
        f.check(f"{name} limits: both are full", [r.endpoint for r in held] == ["c", "a"], held)
        many = [Later(g, [user(f"waits {i}")], headers=RANK[2], timeout=120) for i in range(20)]
        time.sleep(30)
        f.check(f"{name} limits: twenty go on waiting", all(r.waits(0) for r in many), [r.result(0) for r in many if not r.waits(0)])
        refused = "Rate limit exceeded" in (y.dir / "olla.log").read_text()
        f.check(f"{name} limits: the peer refuses {'some' if name == 'tight' else 'none'}", refused == (name == "tight"))
        held[1].close()
        took = wait_for(lambda: any(not r.waits(0) for r in many), 5, "one to begin")
        first = [r.result(0) for r in many if not r.waits(0)]
        f.check(f"{name} limits: a place here is taken at once", took < 2 and first == [("a", 200)], (took, first))
        g.shutdown()


def scenario_peers_wait_large(f):
    """The peer accepts less than its caller. What it refuses says nothing against it."""
    a, c = (Mock(f, host, ["m"], "m") for host in "ac")
    hold = f.dir / "a.hold"
    queue = {"proxy": {"queue": {**QUEUE, "max_wait": "4s"}}}
    pair(f, [endpoint(a, 10, 8, ["m"], hold_files=[str(hold)])], [endpoint(c, 100, 8, ["m"])], x_side=queue,
         y_side={**queue, "server": {"rate_limits": {"global_requests_per_minute": 0, "per_ip_requests_per_minute": 0},
                                     "request_limits": {"max_body_size": 1 << 20, "max_header_size": 1 << 20}}})
    large = [user("x" * (8 << 20))]
    got = [host_and_status(f.send(large)) for _ in range(12)]
    f.check("an own host serves what is too large for the peer", got == [("a", 200)] * 12, got)
    hold.touch()
    time.sleep(2.5)
    late = [Later(f, large) for _ in range(6)]
    got = [r.result(20)[1] for r in late]
    f.check("with that host held it is still too large in the end", got == [413] * 6, got)
    r = f.send([user("small")])
    f.check("the peer still gets the others", host_and_status(r) == ("peer", 200), host_and_status(r))


def scenario_peers_wait_restart(f):
    """The peer restarts while a request waits there."""
    y, c, hold, held = held_pair(f, places=1, max_wait="40s")
    for how in (signal.SIGTERM, signal.SIGKILL):
        mine = Later(f, [user(f"waits through {how.name}")], headers=RANK[5], timeout=60)
        wait_for(lambda: queue_stats(y)["waiting"] == 1, 10, "it to wait at the peer")
        y.proc.send_signal(how)
        time.sleep(0.5)
        for r in held:
            r.close()
        y.proc.wait(20)
        ended = not mine.waits(0.5)
        y.proc = y.spawn([y.olla_bin, "-c", str(y.dir / "olla.yaml")], f"olla-{how.name}")
        wait_for(lambda: y.healthy() >= {"c"}, 20, "the peer to be back")
        if how == signal.SIGTERM:
            got = mine.result(30)
            f.check("a clean restart only makes it wait longer", not ended and got == ("peer", 200), (ended, got))
            held = [mine.reply]
            wait_for(lambda: "m" in listed(f) and "peer" in f.healthy(), 20, "the first Olla to see it again")
            time.sleep(2.5)
        else:
            hold.unlink()  # nothing of the answer reached the client, so the host here takes it
            got = mine.result(30)
            f.check("a killed peer does not end a request that reached no byte of its answer",
                    got == ("a", 200) and ran_on([c], "SIGKILL") is None, got)
            mine.reply.close()
            hold.touch()
            time.sleep(2.5)
    wait_for(lambda: "m" in listed(f) and "peer" in f.healthy(), 20, "the first Olla to see it again")
    time.sleep(2.5)
    held = y.send([user("agent")], stream=True, headers=RANK[2])
    mine = Later(f, [user("the first Olla stops")], headers=RANK[5], timeout=60)
    wait_for(lambda: queue_stats(y)["waiting"] == 1, 10, "it to wait at the peer")
    f.proc.send_signal(signal.SIGTERM)
    stopped = time.monotonic()
    got = mine.result(5)
    text = mine.reply.drain().decode()
    f.check("the first Olla refuses it as soon as it stops itself", got[1] == 503 and mine.reply.headers.get("Retry-After") == "5"
            and "shutting down" in text, (got, text))
    f.proc.wait(20)
    f.check("and is not held up", time.monotonic() - stopped < 3, time.monotonic() - stopped)
    f.check("the peer forgets it", wait_for(lambda: queue_stats(y)["waiting"] == 0, 5, "the peer to forget it") < 2 and ran_on([c], "stops") is None)
    held.close()


def scenario_peers_wait_gone(f):
    """The linked gateway is killed while a request of ours waits in its line."""
    y, c, hold, held = held_pair(f, places=1, max_wait="60s")
    mine = Later(f, [user("rank 5")], headers=RANK[5], timeout=90)
    wait_for(lambda: queue_stats(y)["waiting"] == 1, 10, "it to wait at the peer")
    y.proc.kill()
    y.proc.wait(20)
    for r in held:
        r.close()
    hold.unlink()  # the host here can take it now
    wait_for(lambda: "a" in f.healthy(), 20, "the own host to take requests again")
    got = mine.result(60)
    f.check("the own host takes a request the killed gateway took with it", got == ("a", 200), got)
    mine.reply.close()
    time.sleep(2.1)  # sums are kept for two seconds
    recent = [r for r in get_json(f.port, "/internal/stats/requests?recent=50")[1]["recent"] if r["model"] == "m"]
    f.check("the record says it was tried again on another host",
            [(r["host"], r["attempts"] > 1) for r in recent] == [("a", True)], recent)


def scenario_peers_wait_proxy(f):
    """A reverse proxy between the two gives up on answers that take too long."""
    y = f.sibling("far")
    c = Mock(f, "c", ["m"], "m", chunks=200)
    queue = {"queue": {**QUEUE, "max_wait": "120s"}}
    y.start_olla([endpoint(c, 100, 2, ["m"])], proxy=queue)
    proxies = {"like nginx": CuttingProxy(y.port, 60), "impatient": CuttingProxy(y.port, 6)}
    sides = {}
    for name, proxy in proxies.items():
        sides[name] = f.sibling(name.replace(" ", "-"))
        sides[name].start_olla([{"name": "peer", "url": f"http://127.0.0.1:{proxy.port}", "peer": True, "check_interval": "2s", "check_timeout": "1s"}], proxy=queue)
    # The report of changes is held back for as long as a request, so it shows first what is cut.
    wait_for(lambda: proxies["impatient"].cuts >= 2, 40, "the first Olla to learn")
    time.sleep(3)
    held = [y.send([user(f"agent {i}")], stream=True, headers=RANK[2]) for i in range(2)]
    mine = {name: Later(side, [user(f"waits {name}")], headers=RANK[5], timeout=120) for name, side in sides.items()}
    f.check("longer than a minute", mine["like nginx"].waits(62) and mine["impatient"].waits(0), [r.result(0) for r in mine.values()])
    agent = Later(y, [user("agent behind")], headers=RANK[2])
    cuts = {name: proxy.cuts for name, proxy in proxies.items()}
    for r in held:
        r.close()
    for name, r in mine.items():
        f.check(f"a proxy {name} does not end the wait", r.result(5) == ("peer", 200) and r.took > 60, (r.result(0), r.took, cuts))
    f.check("and an agent that came later is behind", agent.waits(1))


def scenario_peers_wait_refused(f):
    """The host at the peer turns down a request that has waited for it there."""
    a, s = Mock(f, "a", ["mid"], "mid"), Saguaro(f, "s", ["big"], 2)
    s.set(settle=False, capacity=True, refuse="switch", installed={m: {"slots": 2, "context": 131072, "load_ms": 500} for m in ("big", "mid")})
    hold = f.dir / "a.hold"
    queue = {"proxy": {"queue": {**QUEUE, "max_wait": "60s"}}}
    y = pair(f, [endpoint(a, 100, 1, ["mid"], hold_files=[str(hold)])], [saguaro_endpoint(s, 100, 0, ["big", "mid"])], x_side=queue, y_side=queue)
    hold.touch()
    time.sleep(2.5)
    held = [y.send([user(f"agent {i}")], "big", stream=True, headers=RANK[2]) for i in range(2)]
    f.check("the peer's host is full", [host_and_status(r) for r in held] == [("s", 200)] * 2, held)
    asked = s.stats()["requests"]
    mine = Later(f, [user("wants the other model")], model="mid", headers=RANK[5])
    wait_for(lambda: (queue_stats(f)["waiting"], queue_stats(y)["waiting"]) == (1, 1), 5, "it to wait at both")
    y.close_streams()
    wait_for(lambda: queue_stats(y)["waiting"] == 0 and s.stats()["requests"] > asked, 10, "the host to be asked")
    f.check("it waits at home then, and the host is asked once", mine.waits(3) and queue_stats(y)["waiting"] == 0
            and s.stats()["requests"] == asked + 1, (mine.result(0), queue_stats(y), s.stats()))
    known = lambda g: next((v["loaded"] for m, v in fleet_report(g)[1].items() if m == "mid"), None)
    f.check("no load is expected there", known(y) is False and s.stats()["swaps"] == 0, known(y))
    hold.unlink()
    f.check("and it gets the own host when that is back", mine.result(10) == ("a", 200), mine.result(0))
    mine.reply.close()
    hold.touch()
    time.sleep(2.5)
    asked = s.stats()["requests"]
    again = Later(f, [user("the peer has a place at once")], model="mid", headers=RANK[5])
    f.check("a refusal without a wait is no answer either", again.waits(2) and s.stats()["requests"] == asked + 1, again.result(0))
    hold.unlink()
    f.check("and the own host gets that one, too", again.result(10) == ("a", 200), again.result(0))
    again.reply.close()
    time.sleep(2.1)  # sums are kept for two seconds
    counts = [(q["refused"], q["given_up"]) for q in (queue_stats(f), queue_stats(y))]
    recent = [r for r in get_json(f.port, "/internal/stats/requests")[1]["recent"] if r["model"] == "mid"]
    f.check("both are counted once, where they came from", counts == [(0, 0)] * 2 and [r["host"] for r in recent] == ["a", "a"], (counts, recent))


def scenario_peers_wait_older(f):
    """One side does not know of the wait."""
    if not f.old_peer:
        f.check("with an older version (--old-peer)", None)
        return
    for side in ("second", "first"):
        g = f.sibling(side)
        x, y = Mock(g, "a", ["m"], "m"), Mock(g, "c", ["m"], "m")
        hold = g.dir / "a.hold"
        queue = {"proxy": {"queue": {**QUEUE, "max_wait": "60s"}}}
        if side == "first":
            g.olla_bin = f.old_peer
        other = pair(g, [endpoint(x, 100, 1, ["m"], hold_files=[str(hold)])], [endpoint(y, 100, 1, ["m"])], x_side=queue, y_side=queue,
                     y_bin=f.old_peer if side == "second" else f.olla_bin)
        if get_json((g if side == "first" else other).port, "/olla/fleet")[1].get("waits"):
            f.check(f"an older {side} Olla that does not know of the wait (--old-peer)", None)
            continue
        hold.touch()
        time.sleep(2.5)
        held = other.send([user("agent")], stream=True, headers=RANK[2])
        mine = Later(g, [user("rank 5")], headers=RANK[5])
        f.check(f"an older {side} Olla: the request waits at the first only", mine.waits(3) and queue_stats(other)["waiting"] == 0
                and queue_stats(g)["waiting"] == 1, mine.result(0))
        held.close()
        f.check(f"an older {side} Olla: it gets the place when nobody waits there", mine.result(8) == ("peer", 200), mine.result(0))


def scenario_client_keys(f):
    # a gets each client's own key. b gets Olla's, as without the option.
    a, b = Mock(f, "a", ["m"], "m"), Mock(f, "b", ["n"], "n")
    own = {"type": "bearer", "token": "olla-own"}
    f.start_olla([endpoint(a, 100, 8, ["m"], auth={**own, "forward_client_key": True}),
                  endpoint(b, 90, 8, ["n"], auth=own)])

    def seen(mock):
        h = mock.last_request()["headers"]
        return h.get("Authorization"), h.get("X-Api-Key")

    for label, kw, want in [
        ("OpenAI client", {"headers": {"Authorization": "Bearer client-1"}}, ["Bearer client-1"]),
        ("another client", {"headers": {"Authorization": "Bearer client-2"}}, ["Bearer client-2"]),
        ("Anthropic client", {"headers": {"X-Api-Key": "client-3"}, "path": ANTHROPIC}, ["Bearer client-3"]),
        ("no key", {}, None),
    ]:
        f.send([user(label)], **kw)
        f.check(f"{label}: host sees {want}", seen(a) == (want, None), seen(a))
    f.send([user("own")], model="n", headers={"Authorization": "Bearer client-1"})
    f.check("a host without the option never sees a client's key", seen(b) == (["Bearer olla-own"], None), seen(b))


def scenario_rank(f):
    # Only a holds the model; what b and c hold is idle.
    a, b, c = [Mock(f, n, ["m", "x"], loaded) for n, loaded in zip("abc", "mxx")]
    f.start_olla([endpoint(m, p, 1, ["m", "x"]) for m, p in ((a, 100), (b, 90), (c, 80))],
                 proxy={"rank_routing": {"enabled": True}})
    low = {"X-Saguaro-Priority": "low"}
    f.send([user("hold a")], stream=True)
    got = f.send([user("free slots, normal")]).endpoint
    f.check("normal overflows onto the host with the model", got == "a", got)
    got = f.send([user("free slots, low")], headers=low).endpoint
    f.check("low takes a free slot instead", got == "b", got)
    f.send([user("hold b")], stream=True, headers=low)
    f.send([user("hold c")], stream=True, headers=low)

    for label, want, kw in [
        ("low header", ("c", "1"), {"headers": low}),
        ("rank header", ("c", "1"), {"headers": {"X-Priority-Rank": "1", "X-Saguaro-Priority": "high"}}),
        ("body field over header", ("c", "0"), {"headers": {"X-Saguaro-Priority": "high"}, "priority": 0}),
        ("Anthropic header", ("c", "1"), {"headers": low, "path": ANTHROPIC}),
        ("Anthropic body field", ("c", "3"), {"priority": 3, "path": ANTHROPIC}),
        ("no rank", ("a", "5"), {}),
        ("high header", ("a", "9"), {"headers": {"X-Saguaro-Priority": "high"}}),
        ("unusable body field", ("a", "5"), {"priority": 100}),
    ]:
        r = f.send([user(f"full, {label}")], **kw)
        f.check(f"all full, {label}: goes to {want[0]} as rank {want[1]}", (r.endpoint, r.rank) == want,
                (r.status, r.endpoint, r.rank))

    f.send([user("forwarding")], headers={"X-Priority-Rank": "1", **low}, priority="LOW")
    req = c.last_request()
    seen = req["headers"].get("X-Priority-Rank"), req["headers"].get("X-Saguaro-Priority"), req["body"].get("priority")
    f.check("rank headers and body field are forwarded unchanged", seen == (["1"], ["low"], "LOW"), seen)

    chat = Chat(f, "pinned while full")
    first = chat.say().endpoint
    r = chat.say(headers=low)
    f.check("a pin wins over a low rank", (first, r.endpoint, r.sticky, r.rank) == ("a", "a", "hit", "1"),
            (first, r.endpoint, r.sticky, r.rank))


def scenario_clients(f):
    # a and b hold the same model, but bob may not use b. c is bob's alone.
    a, b, c = Mock(f, "a", ["m"], "m"), Mock(f, "b", ["m", "only-b"], "m"), Mock(f, "c", ["n"], "n")
    keys = {n: f"{n}-olla-key-0123456789" for n in ("admin", "alice", "bob", "guest")}
    own = {"type": "bearer", "token": "olla-own"}

    def client(name, hosts, **extra):
        return {"name": name, "key": keys[name], "keychain": hosts, **extra}

    f.start_olla(
        [endpoint(a, 100, 1, ["m"], auth=own), endpoint(b, 90, 1, ["m", "only-b"], auth=own),
         endpoint(c, 80, 1, ["n"])],
        proxy={"rank_routing": {"enabled": True}}, key=keys["admin"],
        clients=[
            client("admin", {h: {"shared": True} for h in "abc"}),
            client("alice", {"a": {"key": "alice-on-a"}, "b": {"shared": True}}, max_rank=9),
            client("bob", {"a": {"key": "bob-on-a"}, "c": {"key": "bob-on-c"}}, max_rank=3),
            client("guest", {}, requests_per_minute=2),
        ])
    alice, bob, guest = (bearer(keys[n]) for n in ("alice", "bob", "guest"))

    def get(path, headers):
        """Returns (status, body text) of a page that need not be JSON."""
        conn = http.client.HTTPConnection("127.0.0.1", f.port, timeout=5)
        try:
            conn.request("GET", path, headers=headers)
            resp = conn.getresponse()
            return resp.status, resp.read().decode()
        finally:
            conn.close()

    def seen(mock):
        h = mock.last_request()["headers"]
        return h.get("Authorization"), h.get("X-Api-Key")

    for label, headers, kw, mock, want in [
        ("alice", alice, {}, a, "alice-on-a"),
        ("bob", bob, {}, a, "bob-on-a"),
        ("bob, Anthropic", {"X-Api-Key": keys["bob"]}, {"path": ANTHROPIC}, a, "bob-on-a"),
        ("bob, host without auth", bob, {"model": "n"}, c, "bob-on-c"),
    ]:
        r = f.send([user(label)], headers=headers, **kw)
        got = r.status, r.endpoint, seen(mock)
        f.check(f"{label}: the host sees {want}", got == (200, mock.name, ([f"Bearer {want}"], None)), got)

    lists = ["/olla/models", "/olla/models?include_unavailable=true", "/olla/proxy/v1/models",
             "/olla/openai/v1/models", "/olla/anthropic/v1/models"]
    status = ["/internal/status", "/internal/status/endpoints", "/internal/status/models?detailed=true",
              "/internal/stats/models?include_endpoints=true"]
    for path in lists + status:
        texts = {n: get(path, h)[1] for n, h in (("alice", alice), ("bob", bob))}
        # The endpoint pages name hosts, the others models.
        mine = '"c"' if path in status[:2] else '"n"'
        ok = "only-b" not in texts["bob"] and '"b"' not in texts["bob"] and mine not in texts["alice"]
        f.check(f"{path}: each user sees only their own", ok and mine in texts["bob"], texts)
    got = [get(f"/olla/models/{m}", bob)[0] for m in ("n", "only-b")]
    f.check("another user's model cannot be looked up", got == [200, 404], got)

    proxied = {"X-Forwarded-For": "203.0.113.9"}
    for label, headers in (("no key", {}), ("a wrong key", bearer("not-a-key")), ("a host's key", bearer("olla-own"))):
        got = {p: f.send([user("x")], path=p, headers=headers).status for p in (OPENAI, ANTHROPIC)}
        got |= {p: get(p, {**headers, **proxied})[0] for p in [*lists, *status, "/internal/metrics", "/version"]}
        f.check(f"{label}: 401 everywhere", set(got.values()) == {401}, got)
    got = get("/internal/health", proxied)[0], get("/internal/status", {})[0]
    f.check("health needs no key, nor does status on the dashboard's own machine", got == (200, 200), got)

    def forwarded(mock):
        req = mock.last_request()
        return req["headers"].get("X-Saguaro-Priority"), req["body"].get("priority")

    high = {"X-Saguaro-Priority": "high"}
    r = f.send([user("claims")], headers={**bob, **high}, priority=9)
    got = r.rank, *forwarded(a)
    f.check("max_rank caps the rank used and forwarded", got == ("3", ["low"], 3), got)
    r = f.send([user("claims")], headers={**alice, **high}, priority=9)
    got = r.rank, *forwarded(a)
    f.check("one with a higher max_rank may claim more", got == ("9", ["high"], 9), got)

    def raw(path, headers, method="POST", body=b""):
        """Sends exactly these bytes. Returns (status, body, headers) and whether a, bob's only host for m, saw it."""
        before = a.last_request()
        conn = http.client.HTTPConnection("127.0.0.1", f.port, timeout=10)
        try:
            conn.request(method, path, body, {"Content-Type": "application/json", **headers})
            resp = conn.getresponse()
            return resp.status, resp.read(), dict(resp.headers), a.last_request() != before
        finally:
            conn.close()

    swaps = a.stats()
    for method, path in [
        ("GET", "/unload"), ("POST", "/api/models/unload"), ("GET", "/logs/stream"), ("GET", "/running"), ("GET", "/upstream/m/v1/models"),
        ("POST", "/api/pull"), ("DELETE", "/v1/models/m"), ("GET", "/v1/chat/completions"), ("GET", "/v1/models/%2e%2e/%2e%2e/unload"),
        ("GET", "/v1/models/%252e%252e/%252e%252e/unload"),
    ]:
        got = {prefix: raw(prefix + path, alice, method) for prefix in ("/olla/proxy", "/olla/openai")}
        ok = all((r[0] == 403 and b"error" in r[1]) or r[0] == 307 or r[0] == 301 for r in got.values())
        f.check(f"{method} {path} is not for clients", ok and not any(r[3] for r in got.values()), got)
    f.check("and nothing was unloaded", a.stats() == swaps, a.stats())
    got = raw("/olla/openai/v1/models/m", alice, "GET")[0]
    f.check("looking up a model is", got != 403, got)

    chat = json.dumps({"model": "m", "messages": [user("cap")]})[:-1]
    for value in ("10", "9.0", '"9.0"', '"+9"', "0.9e1", '"urgent"', "true", "[9]"):
        for name in ("priority", "Priority"):
            status, *_ = raw(OPENAI, bob, body=f'{chat}, "{name}": {value}}}'.encode())
            got = status, a.last_request()["body"].get(name)
            f.check(f"max_rank caps {name}: {value}", got in ((200, 3), (200, "3"), (200, "low")), got)
    full = (chat + ', "priority": 9}').encode()
    for label, body, extra, want in [
        ("a byte order mark", b"\xef\xbb\xbf" + full, {}, 400), ("junk before the JSON", b"x" + full, {}, 400),
        ("another content type", b"x" + full, {"Content-Type": "text/plain"}, 400),
        ("compression", gzip.compress(full), {"Content-Encoding": "gzip"}, 415),
    ]:
        got = raw(OPENAI, {**bob, **extra}, body=body)
        f.check(f"max_rank cannot be hidden by {label}", got[0] == want and not got[3], got)
    got = raw(OPENAI, alice, body=b" " + full)[0]
    f.check("a user without a cap may send any body", got == 200, got)

    def answer(path, model):
        r = f.send([user("x")], model=model, path=path, headers=bob)
        varies = {"date", "content-length", "x-olla-request-id", "request-id", "x-olla-response-time"}
        body = json.loads(r.body) if r.body[:1] == b"{" else r.body.decode()
        if isinstance(body, dict):
            body.pop("request_id", None)
        return r.status, str(body).replace(model, "MODEL"), {k: v for k, v in r.headers.items() if k.lower() not in varies}

    for path in (OPENAI, "/olla/openai/v1/chat/completions", ANTHROPIC):
        got = answer(path, "only-b"), answer(path, "no-such")
        f.check(f"{path}: a hidden model looks like none", got[0] == got[1] and got[0][0] == 404, got)
    got = [get(f"/olla/models/{m}", bob)[1].replace(m, "MODEL") for m in ("only-b", "no-such")]
    f.check("also when looked up", got[0] == got[1], got)

    # Same words and the same session ID.
    session = {"X-Olla-Session-ID": "same"}
    got = [f.send([user("pin")], headers={**h, **session}).sticky for h in (alice, bob, alice)]
    f.check("pins are per user", got == ["miss", "miss", "hit"], got)

    f.send([user("hold a")], headers=alice, stream=True)
    got = [f.send([user(f"full {i}")], headers=bob, stream=True).endpoint for i in range(6)]
    f.check("overflow never uses a host missing from the keychain", set(got) == {"a"}, got)
    got = f.send([user("full")], headers=alice).endpoint, seen(b)
    f.check("but does for a user who shares it, with Olla's own key", got == ("b", (["Bearer olla-own"], None)), got)
    f.close_streams()

    b_before = b.last_request()
    a.stop()
    down = [f.send([user(f"down {i}")], headers=bob) for i in range(3)]
    got = [r.body for r in down if b"127.0.0.1" in r.body or b"dial" in r.body]
    f.check("errors do not name addresses", not got, got)
    got = [(r.status, r.endpoint) for r in down]
    f.check("nor does failover", all(s in (404, 502, 503) and e != "b" for s, e in got), got)
    f.check("and that host saw nothing", b.last_request() == b_before)
    r = f.send([user("down")], headers=alice)
    f.check("a user who has it fails over", (r.status, r.endpoint) == (200, "b"), (r.status, r.endpoint))

    got = [f.send([user("limit")], headers=guest).status for _ in range(3)]
    f.check("no usable host is an error, then the limit a 429", got[2] == 429 and set(got[:2]) <= {404, 503}, got)
    got = f.send([user("limit")], headers=alice).status
    f.check("limits are per user", got == 200, got)

    log = (f.dir / "olla.log").read_text()
    f.check("the log names the client", '"client":"bob"' in log)
    got = [s for s in (*keys.values(), "alice-on-a", "bob-on-a", "bob-on-c", "olla-own") if s in log]
    f.check("no key is logged", not got, got)


def host_and_status(r):
    return r.endpoint, r.status


def scenario_holds(f):
    a, b = (Mock(f, n, ["m"], "m") for n in "ab")
    files, cards = f.dir / "holds", f.dir / "cards"
    files.mkdir()
    cards.mkdir()
    one, two = files / "a.hold", files / "b.hold"
    f.start_olla([endpoint(a, 100, 8, ["m"], hold_files=[str(one), str(cards)]),
                  endpoint(b, 90, 8, ["m"], hold_files=[str(two)])])

    def ask(text, **kw):
        time.sleep(0.6)  # a hold is noticed within half a second
        return f.send([user(text)], **kw)

    chat, quiet = Chat(f, "held chat"), Chat(f, "quiet chat")
    f.check("chats start on a", [chat.say().endpoint, quiet.say().endpoint] == ["a", "a"])
    running = f.send([user("long")], stream=True)
    one.write_text("game night\x1b[31m until late\nsecond line")
    time.sleep(0.6)
    r = chat.say()
    f.check("a held host's chat moves", (r.endpoint, r.status) == ("b", 200), (r.endpoint, r.status))
    f.check("the running answer goes on", running.resp.read(1) != b"" and a.stats()["in_flight"] == 1, a.stats())
    # b is full, and a would otherwise take the overflow.
    fill = [f.send([user(f"fill {i}")], stream=True).endpoint for i in range(12)]
    f.check("overflow does not reach a held host", set(fill) == {"b"}, fill)
    f.close_streams()
    r = ask("no model", model="")
    f.check("nor does a request without a model", r.endpoint == "b", host_and_status(r))
    r = ask("claude", path=ANTHROPIC)
    f.check("nor does an Anthropic one", r.endpoint == "b", host_and_status(r))
    shown = next(e for e in get_json(f.port, "/internal/status/endpoints")[1]["endpoints"] if e["name"] == "a")
    hold = shown.get("holds", [{}])[0]
    f.check("status shows the hold", (shown.get("paused"), shown["status"], hold.get("path")) == ("held", "healthy", str(one))
            and hold.get("note") == "game night [31m until late", shown)
    seen = a.last_request()
    two.write_text("")
    time.sleep(0.6)
    for label, r in (("chat", chat.say()), ("new", ask("all held")), ("Anthropic", ask("all held", path=ANTHROPIC)),
                     ("provider route", ask("x", path="/olla/openai/v1/chat/completions"))):
        f.check(f"all held, {label}: 503 with Retry-After", (r.status, r.headers.get("Retry-After")) == (503, "30"),
                (r.status, r.body))
    status, _ = fleet_report(f)
    f.check("the fleet report has nothing to offer", status == 503, status)
    two.unlink()
    r = f.send([user("retry")], "unknown-model")
    f.check("an unknown model is no pause", r.headers.get("Retry-After") is None, (r.status, r.body))

    time.sleep(0.6)
    chat.say()
    one.unlink()
    time.sleep(0.6)
    r = chat.say()
    f.check("the moved chat stays where it is", r.endpoint == "b", r.endpoint)
    r = quiet.say()
    f.check("one that was silent is back on its host", r.endpoint == "a", r.endpoint)
    f.check("a saw nothing meanwhile", seen["body"]["messages"][0]["content"] == "long", seen["body"]["messages"][:1])

    card = cards / "t0k3n.json"
    card.write_text(json.dumps({"who": "trainer", "reason": "tuning", "until": "2020-01-01T00:00:00Z", "token": "t0k3n"}))
    r = ask("card")
    f.check("a hold in a directory ends by itself", r.endpoint == "a", r.endpoint)
    card.write_text(json.dumps({"who": "trainer", "reason": "tuning", "until": "2099-01-01T00:00:00Z", "token": "t0k3n"}))
    r = ask("card")
    f.check("and holds before that", r.endpoint == "b", r.endpoint)
    wait_for(lambda: "trainer: tuning" in (f.dir / "olla.log").read_text(), 5, "the hold in the log")
    log = (f.dir / "olla.log").read_text()
    f.check("holds are logged without their token", 't0k3n' not in log and "game night" in log)


def scenario_saguaro(f):
    s = Saguaro(f, "s", ["m", "x/m", "default"])
    b = Mock(f, "b", ["m"], "m")
    f.start_olla(
        [saguaro_endpoint(s, 100, 2, ["m"], model_filter={"exclude": ["*/*", "default"]}), endpoint(b, 90, 8, ["m"])],
        model_aliases={"default": ["m"], "chat": ["m"]},
        model_registry={"routing_strategy": {"type": "strict"}},
        translators={"anthropic": {"enabled": True, "passthrough_enabled": True}})

    names = listed(f)
    f.check("names are filtered out", "x/m" not in names, names)
    r = f.send([user("hi")], "default")
    got = s.last_request()["body"]["model"]
    f.check("olla's own default is rewritten", (r.endpoint, got) == ("s", "m"), (r.endpoint, got))
    r = f.send([user("hi")], "x/m")
    f.check("a filtered name goes nowhere", r.status == 404, r.status)
    _, report = fleet_report(f)
    f.check("nor is it offered to peers", "x/m" not in report and "m" in report, list(report))

    identity = {"X-Session-Id": "s1", "X-Session-Affinity": "s1", "X-Parent-Session-Id": "p1", "X-Title": "t",
                "User-Agent": "tool/1", "X-Saguaro-Max-Wait": "5"}
    meta = {"user_id": "u1"}

    def headers_of(mock):
        got = mock.last_request()["headers"]
        return {k: (got.get(http_name(k)) or [None])[0] for k in identity}

    r = f.send([user("hi")], "chat", path=ANTHROPIC, headers=identity, metadata=meta)
    got = s.last_request()
    f.check("Anthropic requests pass through", (r.endpoint, got["path"], r.headers.get("X-Olla-Mode"), got["body"]["model"])
            == ("s", "/v1/messages", "passthrough", "m"), (host_and_status(r), got["path"], got["body"]))
    f.check("with the client's identity", headers_of(s) == identity and got["body"]["metadata"] == meta, got)
    f.send([user("hi")], headers=identity, prompt_cache_key="k", user="u", metadata={"title": "t"})
    body = s.last_request()["body"]
    f.check("OpenAI ones too", headers_of(s) == identity
            and (body["prompt_cache_key"], body["user"], body["metadata"]) == ("k", "u", {"title": "t"}), body)

    s.set(settle=False, refuse="busy")
    for path in (OPENAI, ANTHROPIC):
        r = f.send([user("hi")], "chat", path=path, headers=identity, metadata=meta)
        f.check(f"a refused {path.split('/')[2]} request goes to the next host", host_and_status(r) == ("b", 200), (host_and_status(r), r.body))
    got = b.last_request()
    f.check("translated on the way", got["path"] == "/v1/chat/completions" and got["body"].get("user") == "u1"
            and headers_of(b) == identity and r.headers.get("X-Olla-Mode") is None, (got, dict(r.headers)))
    f.check("and s stays healthy", "s" in f.healthy())
    s.set(settle=False, refuse="wait_expired")
    r = f.send([user("hi")])
    f.check("wait_expired is passed on", host_and_status(r) == ("s", 503) and b"ERR-10" in r.body, (host_and_status(r), r.body))
    s.set(settle=False, refuse="")

    s.set(status="loading")
    before = s.stats()["requests"]
    r = f.send([user("hi")])
    time.sleep(2.5)  # past a health check, which gets a 503
    f.check("a loading host is left alone", r.endpoint == "b" and s.stats()["requests"] == before, r.endpoint)
    f.check("but not offline", "s" in f.healthy())
    s.set(status="ok")
    r = f.send([user("hi")])
    f.check("and used right after", r.endpoint == "s", r.endpoint)

    s.set(busy=2)
    r = f.send([user("hi")])
    f.check("requests from elsewhere count as load", r.endpoint == "b", r.endpoint)
    s.set(busy=0)
    got = [f.send([user(f"n {i}")], stream=True).endpoint for i in range(2)]
    time.sleep(2.5)
    got += [f.send([user("n 3")], stream=True).endpoint]
    f.check("its own are not counted twice", got == ["s", "s", "b"], got)


def http_name(name):
    return "-".join(part.capitalize() for part in name.split("-"))


def scenario_saguaro_starting(f):
    """An older Saguaro loads its model again and says so without a Retry-After."""
    s = Saguaro(f, "s", ["m"], 4)
    b, c = Mock(f, "b", ["m"], "m"), Mock(f, "c", ["m"], "m")
    for queue in (False, True):
        s.set(settle=False, refuse="starting")
        f.start_olla([saguaro_endpoint(s, 100, 0, ["m"]), endpoint(b, 90, 1, ["m"]), endpoint(c, 80, 1, ["m"])],
                     proxy={"queue": QUEUE} if queue else {})
        how = "with" if queue else "without"
        before = s.stats()["requests"]
        r = f.send([user("right after the start")])
        f.check(f"{how} the queue another host answers", host_and_status(r) == ("b", 200) and s.stats()["requests"] == before + 1,
                (host_and_status(r), s.stats()["requests"] - before, r.body[:200]))
        f.check(f"{how} the queue the host stays healthy", "s" in f.healthy(), f.healthy())
        if queue:
            held = [f.send([user(f"hold {i}")], stream=True) for i in range(2)]
            f.check("the other hosts are full", {h.endpoint for h in held} == {"b", "c"}, [h.endpoint for h in held])
            late = Later(f, [user("waits for the start")])
            f.check("with all others full it waits", late.waits(1.5), late.result(0))
            s.set(settle=False, refuse="")
            f.check("and is answered once the model is there", late.result(15) == ("s", 200), late.result(0))
            f.close_streams()


def scenario_saguaro_idle(f):
    """An older Saguaro is woken by a request, keeps its models while it loads and lists nothing,
    and is asked only for what it has."""
    s, b, hold = Saguaro(f, "s", ["m", "m-alias"]), Mock(f, "b", ["small"], "small"), f.dir / "s.hold"
    ranking = "ranking: [m, q, small]\ntasks: {rest: {at_least: small, exclude: [m, q], aliases: ['m*']}}\n"

    def start(models, listing):
        f.start_olla([saguaro_endpoint(s, 100, 2, models, hold_files=[str(hold)]), endpoint(b, 50, 2, ["small"])],
                     listing=listing, model_ranking_file=ranking_file(f, ranking))

    def restart(models, listing):
        f.proc.terminate()
        f.proc.wait(40)
        start(models, listing)

    s.set(settle=False, unloaded=True)
    start(["m", "m-alias"], "10m")
    r = f.send([user("wake up")], "m")
    f.check("one that was unloaded at the start is loaded by a request", (host_and_status(r), s.stats()["loads"]) == (("s", 200), 1),
            (host_and_status(r), r.model, s.stats()["loads"]))

    s.set(settle=False, status="loading")
    restart([], "10m")
    s.set(settle=False, status="ok")
    wait_for(lambda: "m-alias" in listed(f), 20, "the models of one that was loading at the start")

    restart(["m", "m-alias"], "1s")
    for loads, name in enumerate(("m", "m-alias"), 2):
        s.set(settle=False, unloaded=True)
        time.sleep(4)  # several listings
        f.check(f"its models are still known, {name}", {"m", "m-alias"} <= listed(f), listed(f))
        r = f.send([user("wake up")], name)
        f.check(f"a request loads it again, {name}", (host_and_status(r), s.stats()["loads"]) == (("s", 200), loads),
                (host_and_status(r), r.model, s.stats()["loads"]))
    s.set(settle=False, status="loading")
    f.check("the host lists nothing while it loads", get_json(s.port, "/v1/models")[1]["data"] == [])
    time.sleep(4)
    r = f.send([user("too early")], "m")
    f.check("while it loads the name still means its model", r.status == 503, (host_and_status(r), r.model))
    s.set(status="ok")

    hold.touch()
    time.sleep(2.5)
    s.stop()
    s.args[s.args.index("--models") + 1] = "q"
    s.start()
    s.set(settle=False, unloaded=True)
    time.sleep(4)
    hold.unlink()
    wait_for(lambda: "q" in listed(f), 15, "the new model")
    r = f.send([user("gone")], "m")
    f.check("a model that was replaced during a hold is not asked for there",
            (host_and_status(r), r.model, s.stats()["requests"]) == (("b", 200), "small", 0), (host_and_status(r), r.model, s.stats()))
    f.check("nor listed", not {"m", "m-alias"} & listed(f), listed(f))
    r = f.send([user("new")], "q")
    f.check("the new one is loaded by a request", (host_and_status(r), s.stats()["loads"]) == (("s", 200), 1), (host_and_status(r), s.stats()))


def scenario_saguaro_loaded_only(f):
    s, b = Saguaro(f, "s", ["m"]), Mock(f, "b", ["m", "other"], "other")
    s.set(settle=False, unloaded=True)
    f.start_olla([saguaro_endpoint(s, 100, 2, ["m"], only_when_loaded=True), endpoint(b, 50, 8, ["m", "other"])])
    r = f.send([user("hi")])
    f.check("an unloaded host is not woken", r.endpoint == "b", r.endpoint)
    s.set(unloaded=False)
    chat = Chat(f, "pinned")
    f.check("one with the model loaded is used", chat.say().endpoint == "s")
    s.set(expires_in=30)
    r = chat.say()
    f.check("not when it is about to unload", r.endpoint == "b", r.endpoint)
    s.set(expires_in=600)
    r = f.send([user("again")])
    f.check("but well before that", r.endpoint == "s", r.endpoint)
    b.stop()
    wait_for(lambda: "b" not in f.healthy(), 20, "b offline")
    s.set(unloaded=True)
    for path in (OPENAI, ANTHROPIC):
        r = f.send([user("alone")], path=path)
        f.check(f"alone and unloaded it is a 503, {path.split('/')[2]}", (r.status, r.headers.get("Retry-After")) == (503, "30"), (r.status, r.body))
    f.check("nothing loaded a model", s.stats()["loads"] == 0, s.stats())


def scenario_saguaro_clients(f):
    # s is reached directly, w through a llama-swap in front of it.
    s, w = Saguaro(f, "s", ["m"]), Mock(f, "w", ["m", "n"], "m")
    hold = f.dir / "s.hold"
    keys = {n: f"{n}-olla-key-0123456789" for n in ("alice", "bob")}
    through_swap = {"loaded_models_url": "/running", "loaded_models_format": "llama-swap", "health_check_url": "/health"}
    f.start_olla(
        [saguaro_endpoint(s, 100, 2, ["m"], hold_files=[str(hold)], auth={"type": "bearer", "token": "olla-own"}),
         saguaro_endpoint(w, 90, 8, ["m", "n"], **through_swap)],
        proxy={"rank_routing": {"enabled": True, "rank_header": "X-Saguaro-Rank", "rank_field": "rank"}}, key=keys["alice"],
        model_aliases={"chat": ["m"]},
        translators={"anthropic": {"enabled": True, "passthrough_enabled": True}},
        clients=[
            {"name": "alice", "key": keys["alice"], "keychain": {"s": {"key": "alice-on-s"}, "w": {"key": "alice-on-w"}}, "max_rank": 9},
            {"name": "bob", "key": keys["bob"], "keychain": {"s": {"key": "bob-on-s"}}, "max_rank": 3},
        ])
    alice, bob = {"X-Api-Key": keys["alice"]}, {"X-Api-Key": keys["bob"]}

    def key_seen(mock):
        got = mock.last_request()["headers"]
        return got.get("Authorization"), got.get("X-Api-Key")

    for path in (ANTHROPIC, "/olla/saguaro/v1/messages"):
        r = f.send([user("hi")], path=path, headers=alice, max_tokens=5)
        f.check(f"{path} uses alice's key for the host", (host_and_status(r), key_seen(s), s.last_request()["path"])
                == (("s", 200), (["Bearer alice-on-s"], None), "/v1/messages"), (host_and_status(r), key_seen(s), r.body))
    r = f.send([user("hi")], "chat", path=ANTHROPIC, headers={**bob, "X-Saguaro-Rank": "9"}, rank=8)
    got = s.last_request()
    f.check("bob's rank is capped on the way through", got["headers"].get("X-Saguaro-Rank") == ["3"] and "rank" not in got["body"]
            and got["body"]["model"] == "m", (got["headers"], got["body"]))
    r = f.send([user("hi")], "chat", headers={**bob, "X-Saguaro-Priority": "high"}, priority="high")
    got = s.last_request()
    f.check("he cannot claim high in other words", (got["headers"].get("X-Saguaro-Rank"), got["headers"].get("X-Saguaro-Priority"), got["body"].get("priority"))
            == (["3"], None, None), (got["headers"], got["body"]))
    r = f.send([user("hi")], "chat", headers={**alice, "X-Saguaro-Priority": "high"})
    got = s.last_request()["headers"]
    f.check("alice can, on an older host too", (got.get("X-Saguaro-Rank"), got.get("X-Saguaro-Priority")) == (["9"], ["high"]), got)
    r = f.send([user("count me")], path="/olla/anthropic/v1/messages/count_tokens", headers=alice)
    f.check("tokens are counted without a host", r.status == 200 and json.loads(r.body)["input_tokens"] > 0, (r.status, r.body))
    r = f.send([user("hi")], "n", path=ANTHROPIC, headers=alice)
    f.check("llama-swap passes /v1/messages on", (host_and_status(r), w.last_request()["path"], key_seen(w))
            == (("w", 200), "/v1/messages", (["Bearer alice-on-w"], None)), (host_and_status(r), r.body))

    chat = Chat(f, "claude", style="anthropic")
    first = chat.say(headers=alice)
    r = chat.say(headers=alice)
    f.check("a passthrough chat is pinned", (first.endpoint, r.endpoint, r.sticky) == ("s", "s", "hit"), (first.endpoint, r.endpoint, r.sticky))
    hold.write_text("private words")
    time.sleep(0.6)
    r = f.send([user("hi")], headers=bob)
    f.check("bob's only host is held", (r.status, r.headers.get("Retry-After")) == (503, "30") and b"private" not in r.body, (r.status, r.body))
    status, body = get_json(f.port, "/internal/status/endpoints", headers=bob)
    f.check("he sees that it is paused but not why", [e.get("paused") for e in body["endpoints"]] == ["held"]
            and "private" not in json.dumps(body) and "s.hold" not in json.dumps(body), body)


def scenario_session_ids(f):
    sticky = {"enabled": True, "idle_ttl_seconds": 600, "max_sessions": 1000,
              "key_sources": ["conversation", "session_header"],
              "session_headers": ["X-Olla-Session-ID", "X-Session-Id"], "session_body_fields": ["prompt_cache_key"]}
    a, b = (Mock(f, n, ["m"], "m") for n in "ab")
    f.start_olla([endpoint(a, 100, 1, ["m"]), endpoint(b, 90, 8, ["m"])], proxy={"sticky_sessions": sticky})
    session = {"X-Session-Id": "one"}
    fill = f.send([user("fill")], stream=True)
    chat = Chat(f, "chat")
    f.check("the chat starts on b", chat.say(headers=session).endpoint == "b")
    fill.close()
    wait_for(lambda: a.stats()["in_flight"] == 0, 10, "a to be free")
    time.sleep(0.3)
    r = f.send([user("make a title")], headers=session)
    f.check("a title request follows its session", (r.endpoint, r.headers.get("X-Olla-Sticky-Key-Source")) == ("b", "session_header"),
            (r.endpoint, dict(r.headers)))
    r = f.send([user("compacted")], prompt_cache_key="one")
    f.check("the ID may be in the body", r.endpoint == "b", r.endpoint)
    r = chat.say()
    f.check("without the ID the history finds it", (r.endpoint, r.sticky) == ("b", "hit"), (r.endpoint, r.sticky))
    r = f.send([user("other")], headers={"X-Session-Id": "two"})
    f.check("another session is free to go elsewhere", r.endpoint == "a", r.endpoint)


class Later:
    """A request in the background, to see when and where it gets its answer."""

    def __init__(self, fleet, messages, stream=True, **kw):
        self.reply = self.error = None
        self.start = time.monotonic()

        def run():
            try:
                self.reply = fleet.send(messages, stream=stream, **kw)
            except Exception as e:
                self.error = e
            self.took = time.monotonic() - self.start

        self.thread = threading.Thread(target=run, daemon=True)
        self.thread.start()

    def waits(self, seconds=0.7):
        self.thread.join(seconds)
        return self.thread.is_alive()

    def result(self, timeout=10):
        self.thread.join(timeout)
        if self.thread.is_alive() or self.error:
            return None, str(self.error or "still waiting")
        return self.reply.endpoint, self.reply.status


def queue_stats(f, key=None):
    return get_json(f.port, "/internal/stats/queue", headers=bearer(key))[1]


QUEUE = {"enabled": True, "max_wait": "20s", "retry_after": "7s"}


def scenario_queue(f):
    a, b = Mock(f, "a", ["m"], "m"), Mock(f, "b", ["m"], "m")
    hold = f.dir / "b.hold"
    hold.touch()
    f.start_olla([endpoint(a, 100, 2, ["m"], reserved_slots=1), endpoint(b, 90, 1, [], hold_files=[str(hold)])],
                 proxy={"queue": QUEUE})
    low, high = {"X-Priority-Rank": "2"}, {"X-Priority-Rank": "8"}

    one = f.send([user("low 1")], headers=low, stream=True)
    second = Later(f, [user("low 2")], headers=low)
    f.check("a place is kept from low ranks", one.endpoint == "a" and second.waits())
    top = f.send([user("high 1")], headers=high, stream=True)
    f.check("a higher rank gets it at once", host_and_status(top) == ("a", 200), host_and_status(top))
    third = Later(f, [user("high 2")], headers=high)
    f.check("the next one waits too", third.waits(), third.result(0))
    got = queue_stats(f)
    f.check("the status shows who waits", got["waiting"] == 2 and got["clients"][0]["running"] == 2, got)
    top.close()
    got = third.result()
    f.check("the higher rank is served first", got == ("a", 200) and second.waits(0.3), got)
    f.check("and is told how long it waited", (third.reply.headers.get("X-Olla-Queue-Time") or "").endswith("ms"), dict(third.reply.headers))

    hold.unlink()
    got = second.result()
    f.check("a hold that ends lets the next one in", got == ("b", 200), got)
    f.close_streams()

    # A client that leaves must not hold a place or a turn.
    wait_for(lambda: queue_stats(f)["clients"][0]["running"] == 0, 5, "places to be given back")
    fill = [f.send([user(f"fill {i}")], headers=high, stream=True).endpoint for i in range(3)]
    f.check("full", sorted(fill) == ["a", "a", "b"], fill)
    conn = http.client.HTTPConnection("127.0.0.1", f.port)
    conn.request("POST", OPENAI, json.dumps({"model": "m", "messages": [user("leaves")]}), {"Content-Type": "application/json"})
    wait_for(lambda: queue_stats(f)["waiting"] == 1, 5, "the request to wait")
    conn.close()
    took = wait_for(lambda: queue_stats(f)["waiting"] == 0, 5, "it to be forgotten")
    f.check("a client that leaves is forgotten", took < 2, took)
    before = a.stats()["in_flight"], b.stats()["in_flight"]
    f.check("and no host got its request", before == (2, 1), before)

    last = Later(f, [user("late")], path=ANTHROPIC, stream=False)
    got = last.result(30)
    f.check("the wait ends with 503 and Retry-After", got[1] == 503 and 19 < last.took < 23
            and last.reply.headers.get("Retry-After") == "7" and b'"type":"error"' in last.reply.body.replace(b" ", b""),
            (got, last.took, last.reply and last.reply.body))
    r = f.send([user("x")], path="/olla/proxy/v1/embeddings", timeout=5)
    f.check("embeddings do not wait", r.headers.get("X-Olla-Queue-Time") is None, r.status)


def scenario_queue_sticky(f):
    a, b = Mock(f, "a", ["m"], "m"), Mock(f, "b", ["m"], "m")
    hold = f.dir / "a.hold"
    f.start_olla([endpoint(a, 100, 1, ["m"], hold_files=[str(hold)]), endpoint(b, 90, 1, ["m"])],
                 proxy={"queue": QUEUE, "sticky_sessions": {"enabled": True, "key_sources": ["session_header"], "max_wait_seconds": 6}})
    mine = {"X-Olla-Session-ID": "mine"}
    r = f.send([user("one")], headers=mine)
    f.check("the chat starts on a", r.endpoint == "a", r.endpoint)
    wait_for(lambda: queue_stats(f)["clients"][0]["running"] == 0, 5, "the place to be given back")
    other = f.send([user("other")], stream=True)
    turn = Later(f, [user("two")], headers=mine)
    f.check("it waits for its host while another is free", other.endpoint == "a" and turn.waits(1.5), turn.result(0))
    other.close()
    got = turn.result()
    f.check("and gets it", got == ("a", 200) and turn.reply.sticky == "hit", (got, turn.reply and turn.reply.sticky))
    late = Later(f, [user("three")], headers=mine)  # a is taken by its own last turn
    got = late.result(12)
    f.check("it moves to a free host when its own stays full", got == ("b", 200) and 4.9 < late.took < 8, (got, late.took))
    f.close_streams()
    time.sleep(0.5)
    r = f.send([user("four")], headers=mine)
    f.check("and does not go back", (r.endpoint, r.sticky) == ("b", "hit"), (r.endpoint, r.sticky))
    hold.touch()
    f.send([user("held")], headers={"X-Olla-Session-ID": "x"}, stream=True)
    time.sleep(0.7)
    hold.unlink()
    f.close_streams()
    time.sleep(0.7)
    r = f.send([user("start")], headers={"X-Olla-Session-ID": "y"})
    hold.touch()
    time.sleep(0.7)
    start = time.monotonic()
    r2 = f.send([user("next")], headers={"X-Olla-Session-ID": "y"})
    took = time.monotonic() - start
    f.check("a held host is left at once", (r.endpoint, r2.endpoint) == ("a", "b") and took < 2, (r.endpoint, r2.endpoint, took))


def scenario_user_limits(f):
    a, b = Mock(f, "a", ["m"], "m"), Mock(f, "b", ["m"], "m")
    keys = {n: f"{n}-olla-key-0123456789" for n in ("user", "agent")}
    both = {"a": {"shared": True}, "b": {"shared": True}}
    f.start_olla([endpoint(a, 100, 8, ["m"]), endpoint(b, 90, 8, ["m"])], key=keys["user"], clients=[
        {"name": "user", "key": keys["user"], "keychain": both},
        {"name": "agent", "key": keys["agent"], "max_rank": 2, "max_concurrent": 3,
         "keychain": {"a": {"shared": True, "max_concurrent": 1}, "b": {"shared": True}}}],
        model_aliases={"default": ["m"], "nowhere": ["no-such"]})
    agent, me = bearer(keys["agent"]), bearer(keys["user"])
    got = [f.send([user(f"agent {i}")], headers=agent, stream=True) for i in range(4)]
    f.check("one on a, then b, then no more", [r.endpoint for r in got[:3]] == ["a", "b", "b"] and got[3].status == 429,
            [host_and_status(r) for r in got])
    f.check("with Retry-After", int(got[3].headers.get("Retry-After") or 0) > 0, dict(got[3].headers))
    r = f.send([user("mine")], headers=me)
    f.check("others are not limited", host_and_status(r) == ("a", 200), host_and_status(r))
    stats = queue_stats(f, keys["agent"])
    f.check("a client sees its own numbers only", [c["name"] for c in stats["clients"]] == ["agent"]
            and stats["clients"][0]["running"] == 3 and not stats["endpoints"], stats)
    got[0].close()
    wait_for(lambda: queue_stats(f, keys["agent"])["clients"][0]["running"] == 2, 5, "the place to be given back")
    r = f.send([user("again")], headers=agent)
    f.check("a client that left has given its place back", host_and_status(r) == ("a", 200), host_and_status(r))

    for path in ("/olla/proxy/v1/models", "/olla/openai/v1/models", "/olla/anthropic/v1/models"):
        names = {m["id"] for m in get_json(f.port, path, headers=me)[1]["data"]}
        f.check(f"{path} lists a usable alias", "default" in names and "nowhere" not in names, names)
    _, report = fleet_report(f, keys["user"])
    f.check("the fleet report does not", "no-such" not in report, list(report))


LOAD_EMPTY = {"model_affinity": {"hot_overflow": 2, "swap_protect": "10m", "load_empty_at_percent": 50}}


def scenario_load_ahead(f):
    """An empty host loads the model once the others are half full, while nobody waits for it."""
    a, b, c = Mock(f, "a", ["m"], "m"), Mock(f, "b", ["m"], "", load_ms=6000), Mock(f, "c", ["m"], "m")
    f.start_olla([endpoint(a, 100, 6, ["m"]), endpoint(b, 100, 2, ["m"]), endpoint(c, 50, 2, ["m"])], proxy=LOAD_EMPTY)
    for i in range(3):
        f.send([user(f"single {i}")])
    time.sleep(1)
    f.check("single requests leave it empty", b.stats()["loads"] == 0, b.stats())
    for i in range(3):
        f.send([user(f"fill {i}")], stream=True)
    began = time.monotonic()
    r = f.send([user("the fourth")], stream=True)
    f.check("at half the next request still goes where the model is loaded", (r.endpoint, time.monotonic() - began < 1.5) == ("a", True),
            (r.endpoint, time.monotonic() - began))
    wait_for(lambda: b.stats()["loads"] == 1, 2, "the load to begin")
    r = f.send([user("during the load")], stream=True)
    f.check("nobody is sent to the host while it loads", (r.endpoint, time.monotonic() - began < 2.5) == ("a", True),
            (r.endpoint, time.monotonic() - began))
    sent = b.last_request()["body"]
    f.check("it is a small request of our own", (sent["model"], sent["max_tokens"]) == ("m", 1) and "fourth" not in json.dumps(sent), sent)
    time.sleep(2.5)  # the host has said meanwhile that the model is starting
    r = f.send([user("later during the load")], stream=True)
    f.check("nor once the host itself says that it loads", (r.endpoint, time.monotonic() - began < 5) == ("a", True),
            (r.endpoint, time.monotonic() - began))
    time.sleep(6)
    r = f.send([user("after the load")], stream=True)
    f.check("then it gets its share", (r.endpoint, b.stats()["loads"]) == ("b", 1), (r.endpoint, b.stats()))


def scenario_load_ahead_peer(f):
    """The host of a peer was restarted: it loads when the peer's turn to join has come."""
    a, low = Mock(f, "a", ["m"], "m"), Mock(f, "low", ["m"], "m")
    c = Mock(f, "c", ["m"], "", load_ms=2000)
    y = pair(f, [endpoint(a, 100, 4, ["m"]), endpoint(low, 40, 4, ["m"], join_at_percent=50)], [endpoint(c, 100, 2, ["m"])], 80,
             x_side={"peer": {"max_active": 2, "join_at_percent": 50}, "proxy": LOAD_EMPTY})
    wait_for(lambda: "m" in listed(f) and fleet_report(y)[1].get("m", {}).get("step") == "empty", 20, "the peer to be empty")
    time.sleep(2.2)
    f.send([user("first")], stream=True)
    r = f.send([user("second")], stream=True)
    time.sleep(1)
    f.check("below its mark it stays empty", (r.endpoint, c.stats()["loads"]) == ("a", 0), (r.endpoint, c.stats()))
    r = f.send([user("third")], stream=True)
    f.check("at the mark the request goes to a loaded host", r.endpoint in ("a", "low"), r.endpoint)
    wait_for(lambda: c.stats()["loads"] == 1, 3, "the peer's host to load")
    time.sleep(5)
    r = f.send([user("fourth")], stream=True)
    f.check("and then the peer comes before the lower host", (r.endpoint, c.stats()["loads"]) == ("peer", 1), (r.endpoint, c.stats()))


def scenario_load_ahead_saguaro(f):
    """A Saguaro refuses the request that makes it load, which must not count as a failure."""
    a, s = Mock(f, "a", ["m"], "m"), Saguaro(f, "s", ["x"])
    s.set(settle=False, capacity=True, unloaded=True, installed={m: {"slots": 2, "context": 131072, "load_ms": 1500} for m in ("x", "m")})
    f.start_olla([endpoint(a, 100, 4, ["m"]), saguaro_endpoint(s, 100, 0, ["m"])], proxy={"queue": QUEUE, **LOAD_EMPTY})
    got = [f.send([user(f"chat {i}")], stream=True).endpoint for i in range(3)]
    f.check("everybody is answered by the loaded host", got == ["a"] * 3, got)
    wait_for(lambda: s.stats()["swaps"] == 1, 3, "the load to begin")
    time.sleep(5)
    r = f.send([user("after the load")], stream=True)
    f.check("the other one is used once it is ready", (host_and_status(r), s.stats()["swaps"]) == (("s", 200), 1), (host_and_status(r), s.stats()))
    log = (f.dir / "olla.log").read_text()
    f.check("no failure is logged", "did not load a model when asked" not in log)


def scenario_context_fit(f):
    a, s = Mock(f, "a", ["m"], "m"), Saguaro(f, "s", ["m"])
    f.start_olla([endpoint(a, 100, 8, ["m"], context_size=8192), saguaro_endpoint(s, 90, 8, ["m"])],
                 proxy={"context_fit": {"enabled": True}})
    long, huge = "many words here " * 4000, "many words here " * 60000
    got = [f.send([user("short")]).endpoint, f.send([user(long)]).endpoint, f.send([user("short")], max_tokens=9000).endpoint]
    f.check("a host whose context is too small is left out", got == ["a", "s", "s"], got)
    r = f.send([user(huge)])
    f.check("the largest judges what seems to fit nowhere", r.endpoint == "s", r.endpoint)
    s.set(context=4096)
    got = f.send([user(long)]).endpoint
    f.check("sizes that change are noticed", got == "a", got)


def scenario_chat_length(f):
    """A chat that the estimate would take past its host's context stays on that host over twelve turns, because the host said how long its last turn was."""
    own, other = Mock(f, "own", ["m"], "m"), Mock(f, "other", ["m"], "m")
    own.set(settle=False, count_prompt=True)  # a token for every four bytes, as its own count says
    f.start_olla([endpoint(own, 100, 8, ["m"], context_size=15000), endpoint(other, 90, 8, ["m"], context_size=1048576)],
                 proxy={"context_fit": {"enabled": True, "bytes_per_token": 2}})

    def size(history):
        return len(json.dumps({"model": "m", "messages": history, "stream": False}))

    def until(history, target):
        """Grows a conversation until a request of it would be target bytes."""
        while size(history) < target:
            history.append(user("more words here "))
        return history

    # The estimate takes two bytes for a token, so it takes the first turn of 28,000 for 14,000
    # tokens, within the host's 15,000, and the host says it took 7,000. The next turn adds
    # 8,500, which makes 36,500: the estimate would take that for 18,250, well past them, but
    # 7,000 for what the host has read already leaves 8,500 to count afresh.
    history = [user("many words here " * 1700)]
    until(history, 28000)
    got = [f.send(history).endpoint]
    f.check("the first turn goes to its own host", got == ["own"], got)
    history += [{"role": "assistant", "content": "sure"}, user("a good deal more to say ")]
    until(history, 36500)
    got = [f.send(history).endpoint]
    f.check("the longer turn stays on the host that read the first", got == ["own"], got)
    history += [{"role": "assistant", "content": "sure"}, user("and on")]
    more = [f.send(history).endpoint]
    history += [{"role": "assistant", "content": "sure"}, user("again")]
    more += [f.send(history).endpoint]
    f.check("and so do the turns after it", more == ["own", "own"], more)

    # Ten turns of it in all, each a little the longer. By the last the estimate would take the
    # chat for over 26,000 tokens, past the host's 15,000, while each turn builds on what the
    # host itself said of the one before it.
    for turn in range(8):
        history += [{"role": "assistant", "content": "sure"}, user("and on ")]
        until(history, 36500 + (turn + 1) * 2000)
        more += [f.send(history).endpoint]
    f.check("and the chat stays over ten turns", more == ["own"] * 10, more)


def scenario_bypass_load(f):
    a, b = Mock(f, "a", ["m", "n"], "m"), Mock(f, "b", ["m", "n"], "m")
    own = {"type": "bearer", "token": "swap-key"}
    f.start_olla([endpoint(a, 100, 2, ["m"], model_slots=True, auth=own), endpoint(b, 90, 2, ["n"], auth=own)])
    a.set(busy=2)
    r = f.send([user("x")])
    f.check("requests that bypass olla fill a host", r.endpoint == "b", r.endpoint)
    a.set(busy=1)
    r = f.send([user("x")], "n")
    f.check("the model they use is not replaced", r.endpoint == "b" and a.stats()["swaps"] == 0, (r.endpoint, a.stats()))
    a.set(busy=0)
    r = f.send([user("x")], "m")
    f.check("and it is used when free", r.endpoint == "a", r.endpoint)
    log = (f.dir / "olla.log").read_text()
    f.check("the slots could be read", "Cannot read the slots" not in log)


def scenario_capacity_report(f):
    """Hosts that say what they can take, one that is too old to, and tasks that name a size."""
    a = Mock(f, "a", ["big", "small"], "big")
    c, old = Saguaro(f, "c", ["big"], slots=4), Saguaro(f, "old", ["big"], slots=2)
    a.set(settle=False, capacity=True, models={"big": {"slots": 3, "context": 1048576}, "small": {"slots": 1, "context": 262144}})
    c.set(settle=False, capacity=True, advised_slots=2, context=1048576, advised_context=262144, context_total=300000)
    hold = f.dir / "a.hold"
    tasks = "  coding: big\n  coding-4096: {at_least: big, context: 4194304}\n"  # the usual sizes need no line
    f.start_olla([endpoint(a, 100, 0, ["big", "small"], model_slots=True, reserved_slots=1, hold_files=[str(hold)]),
                  saguaro_endpoint(c, 90, 0, ["big"]), saguaro_endpoint(old, 80, 0, ["big"])],
                 proxy={"queue": QUEUE, "context_fit": {"enabled": True},
                        "model_affinity": {"hot_overflow": 2, "swap_protect": "1s"}},
                 model_ranking_file=ranking_file(f, "ranking: [big, small]\ntasks:\n" + tasks))

    def limits():
        return {e["name"]: e.get("max_active") for e in queue_stats(f)["endpoints"]}

    f.check("limits come from the hosts, the old one's slots included", limits() == {"a": 3, "c": 2, "old": 2}, limits())
    r = f.send([user("x")], "small")
    wait_for(lambda: limits()["a"] == 1, 6, "the limit of the other model")
    f.check("and follow the model", r.endpoint == "a", r.endpoint)
    wait_for(lambda: f.send([user("back")], "coding-1024").status == 200 and limits()["a"] == 3, 10, "the first model again")

    listed = {m["id"]: m.get("context_length") for m in get_json(f.port, "/olla/proxy/v1/models")[1]["data"]}
    f.check("tasks are listed with their size, if a host has it",
            (listed.get("coding-256"), listed.get("coding-1024")) == (262144, 1048576) and "coding-4096" not in listed, listed)
    r = f.send([user("x")], "coding-4096", timeout=5)
    f.check("a size that no host has is refused at once", r.status == 404 and b"context size" in r.body, (r.status, r.body))
    f.check("and the answer names the largest", b"1024 (1048576 tokens)" in r.body, r.body)
    r = f.send([user("x")], "coding-384", timeout=5)
    f.check("any other size works, without a line for it", (r.status, r.endpoint) == (200, "a") and "coding-384" not in listed, (r.status, r.endpoint))
    r = f.send([user("x")], "coding-4095", timeout=5)
    f.check("or is refused like a written one", r.status == 404 and b"1024 (1048576 tokens)" in r.body, (r.status, r.body))

    hold.touch()
    time.sleep(0.7)
    r = f.send([user("x")], "coding-256")
    f.check("256K goes to another host that has it", r.endpoint == "c", r.endpoint)
    late = Later(f, [user("x")], model="coding-1024")
    f.check("1M waits for the only one", late.waits(1), late.result(0))
    hold.unlink()
    got = late.result()
    f.check("until its hold ends", got == ("a", 200), got)

    hold.touch()
    c.set(context_active=290000)
    late = Later(f, [user("x")], model="coding-256", max_tokens=20000)
    f.check("a chat waits for context memory", late.waits(1), late.result(0))
    r = f.send([user("x")], "coding-256", max_tokens=100, timeout=5)
    f.check("a short one does not", r.endpoint == "c", r.endpoint)
    c.set(settle=False, context_active=0)
    got = late.result()
    f.check("and starts when there is some", got == ("c", 200), got)

    c.set(status="switching", target="other")
    late = Later(f, [user("x")], model="coding-256")
    shown = next(e for e in get_json(f.port, "/internal/status/endpoints")[1]["endpoints"] if e["name"] == "c")
    f.check("a switching host gets nothing", late.waits(1) and shown.get("coming_model") == "other", shown)
    c.set(settle=False, status="ok")
    got = late.result()
    f.check("until it is ready", got == ("c", 200), got)


def scenario_installed_models(f):
    """Hosts that list what they have installed and switch when a request names it."""
    def models(load_ms=1500, **own):
        return {m: {"slots": 2, "context": 131072, "load_ms": load_ms, **own.get(m, {})} for m in ("big", "mid", "small")}

    a, b, old = (Saguaro(f, n, [m]) for n, m in (("a", "big"), ("b", "small"), ("old", "small")))
    a.set(settle=False, capacity=True, installed=models())
    b.set(settle=False, capacity=True, installed=models(mid={"no_images": True}))
    ranking = "ranking: [big, mid, small]\ntasks: {chat: big, coding: mid, tiny: {at_least: small, exclude: [big, mid]}}\n"
    f.start_olla([saguaro_endpoint(a, 100, 0, ["big", "mid", "small"]), saguaro_endpoint(b, 90, 0, ["big", "mid", "small"]),
                  saguaro_endpoint(old, 80, 0, ["small"])],
                 proxy={"queue": QUEUE, "model_affinity": {"swap_protect": "4s"}}, model_ranking_file=ranking_file(f, ranking))

    def shown(name):
        return next(e for e in get_json(f.port, "/internal/status/endpoints")[1]["endpoints"] if e["name"] == name)

    def swaps():
        return a.stats()["swaps"], b.stats()["swaps"]

    listed = shown("b")
    f.check("models that are not loaded are shown", [m["model"] for m in listed.get("installed_models", [])] == ["big", "mid"], listed)
    page = get_json(f.port, "/internal/status/models?detailed=true&group=family")[1]
    mid = next(m for g in page["model_groups"] for m in g["models"] if m["name"] == "mid")
    where = {h["name"]: (h.get("state"), h.get("slots"), h.get("context")) for h in mid["hosts"]}
    f.check("the models page has them with what the hosts say", (mid.get("params"), mid.get("quant"), mid.get("size"), mid["level"], mid["tasks"], where)
            == ("35B", "mock-q4", "19.56 GB", 2, ["coding"], {"a": ("installed", 2, 131072), "b": ("installed", 2, 131072)}), mid)
    f.check("an older server is used as before", "installed_models" not in shown("old") and "small" in listed_models(f), shown("old"))

    image = {"role": "user", "content": [{"type": "image_url", "image_url": {"url": "data:image/png;base64,AAAA"}}]}
    f.check("a loaded better model answers without a load", f.send([user("x")], "coding").endpoint == "a" and swaps() == (0, 0), swaps())
    burst = [Later(f, [user(f"load {i}")], model="mid", stream=False) for i in range(2)]
    wait_for(lambda: shown("b").get("coming_model") == "mid" or shown("a").get("coming_model") == "mid", 5, "the switch to show")
    time.sleep(1)  # its port is closed by now
    f.check("a host that switches is not offline", {"a", "b"} <= f.healthy(), f.healthy())
    got = [x.result(20) for x in burst]
    f.check("requests wait for the load and get their answer", got == [("b", 200)] * 2, got)
    f.check("one host loaded it once, and not the last one of a task", swaps() == (0, 1), swaps())
    r = f.send([image], "coding")
    f.check("a picture goes where the model can see it", (r.endpoint, r.model) == ("a", "big"), (r.endpoint, r.model))

    b.set(settle=False, installed=models(load_ms=600, small={"fails": True}))
    old.stop()
    wait_for(lambda: "old" not in f.healthy(), 15, "the old one to be gone")
    chats = Chat(f, "one chat", "chat"), Chat(f, "another chat", "coding")
    got = [c.say().endpoint for c in chats]
    f.close_streams()
    late = Later(f, [user("x")], model="tiny", stream=False)
    f.check("models that chats have just used are not swapped", got == ["a", "b"] and late.waits(2.5) and swaps() == (0, 1), (got, swaps()))
    got = late.result(25)
    f.check("after a failed load another host takes over", got == ("a", 200), got)
    f.check("with one try each", swaps() == (1, 2), swaps())


def scenario_two_swaps(f):
    """Two loads between two polls: the report shows the second and never the first."""
    c = Mock(f, "c", ["m", "n"], "m")
    f.start_olla([endpoint(c, 100, 4, ["m", "n"])])

    def seen():
        models = fleet_report(f)[1]
        return models["m"]["loaded"], models["n"]["loaded"]

    for i in range(2):  # a poll that comes between the two loads would hide the fault
        f.send([user(f"n {i}")], model="n")
        f.send([user(f"m {i}")], model="m")
        try:
            wait_for(lambda: seen() == (True, False), 8, "two of the host's reports to count")
        except TimeoutError:  # the check below says what it was
            pass
        f.check(f"the host's own report counts after two loads, round {i + 1}",
                (*seen(), c.stats()["loaded"]) == (True, False, "m"), (*seen(), c.stats()["loaded"]))


def scenario_models_page(f):
    """Every model against every host: Saguaros of both ages, a filter, a linked Olla."""
    def model(params, size, **extra):
        return {"slots": 2, "context": 131072, "aliases": extra.pop("aliases", []), "extra": {"params": params, "size_bytes": size, **extra}}

    big, mid, uncut = "Qwen9-35B-A3B-UD-Q4_K_XL", "Gem-12B-Q8_0", "Gem-12B-uncut-Q8_0"
    new, old, picky, gone, far = (Saguaro(f, n, m) for n, m in (("new", [big]), ("old", [mid]), ("picky", [mid]), ("gone", [mid]), ("far", [big])))
    # What a host does not know it leaves out, or here sends as null.
    new.set(settle=False, capacity=True, installed={big: model("35B", 21_000_000_000, aliases=["fast"]), mid: model(None, None, quant=None)})
    picky.set(settle=False, capacity=True, installed={mid: model("12B", 13_000_000_000), big: model("35B", 21_000_000_000), uncut: model("12B", 13_000_000_000)})
    far.set(settle=False, capacity=True, installed={big: model("35B", 21_000_000_000), "far-only": model("7B", 5_000_000_000)})
    hold, key = f.dir / "old.hold", {n: f"{n}-olla-key-0123456789" for n in ("alice", "bob")}
    x_side = {"model_ranking_file": ranking_file(f, f"ranking: [{big}, {mid}, nowhere-70B-Q2_K]\ntasks: {{chat: {big}, coding: {mid}}}\n"), "clients": [
        {"name": "alice", "key": key["alice"], "keychain": {h: {"shared": True} for h in ("new", "old", "picky", "gone", "peer")}},
        {"name": "bob", "key": key["bob"], "keychain": {h: {"shared": True} for h in ("old", "picky")}}]}
    y_ranking = f.dir / "y.yaml"
    y_ranking.write_text(f"ranking: [{big}]\ntasks: {{writing: {big}}}\n")
    pair(f, [saguaro_endpoint(new, 100, 0, []), saguaro_endpoint(old, 90, 0, [], hold_files=[str(hold)]), saguaro_endpoint(gone, 70, 0, []),
             saguaro_endpoint(picky, 80, 0, [], only_when_loaded=True, model_filter={"exclude": ["*uncut*"]})],
         [saguaro_endpoint(far, 100, 0, [])], x_side=x_side, y_side={"model_ranking_file": str(y_ranking), "peer_key": key["alice"]})

    def table(who=None):
        status, answer = get_json(f.port, "/internal/status/models?catalogue=true", headers=bearer(who and key[who]))
        hosts, rows = answer["catalogue"]["hosts"], {}
        for m in answer["catalogue"]["models"]:
            m["on"] = {h["name"]: tuple(v for v in (k["state"], k.get("free"), k.get("kept_away")) if v is not None) for h, k in zip(hosts, m["marks"])}
            rows[m["name"]] = m
        return {h["name"]: h for h in hosts}, rows, json.dumps(answer)

    gone.stop()
    wait_for(lambda: "gone" not in f.healthy() and table()[1].get("far-only"), 20, "the linked Olla's models, and one host less")
    time.sleep(2.5)
    hosts, rows, _ = table()
    f.check("one row for each model, and none for aliases, tasks and what only the ranking has", list(rows) == [big, mid, "far-only", uncut], list(rows))
    f.check("the best model", rows[big]["on"] == {"gone": ("unknown",), "new": ("loaded", 2), "old": ("unknown",), "peer": ("loaded", 2),
                                                 "picky": ("installed", "only_when_loaded")}, rows[big]["on"])
    f.check("one that some have", {h: rows[mid]["on"][h] for h in ("new", "old", "picky", "peer")}
            == {"new": ("installed",), "old": ("loaded", 2), "picky": ("loaded", 2), "peer": ("absent",)}, rows[mid]["on"])
    f.check("one that a filter keeps away", rows[uncut]["on"]["picky"] == ("installed", "model_filter")
            and next(m for m in rows[uncut]["marks"] if m.get("rule"))["rule"] == "exclude: *uncut*", rows[uncut])
    f.check("one that is only on the linked Olla", rows["far-only"]["on"] == {"gone": ("unknown",), "new": ("absent",), "old": ("unknown",),
                                                                            "peer": ("installed",), "picky": ("absent",)}, rows["far-only"]["on"])
    got = [(m.get("level"), m.get("tasks"), m.get("params"), m.get("size"), m.get("quant"), m.get("guessed")) for m in (rows[big], rows["far-only"])]
    f.check("size, quant, level and tasks", got == [(1, ["chat", "coding"], "35B", "19.56 GB", "mock-q4", ["family", "active_params"]),
                                                    (None, None, None, None, None, ["family"])], got)  # the peer does not say more
    f.check("what the lists cover", {h: hosts[h].get("lists") for h in ("new", "old", "picky", "peer")}
            == {"new": "installed", "old": "loaded", "picky": "installed", "peer": "offered"}, hosts)
    f.check("who may use a host", (hosts["old"]["clients"], hosts["new"]["clients"]) == (["alice", "bob"], ["alice"]), hosts)

    hold.write_text("a private reason")
    wait_for(lambda: table()[0]["old"].get("paused") == "held", 5, "the hold")
    f.check("a held host has no free places", table()[1][mid]["on"]["old"] == ("loaded",), table()[1][mid]["on"])
    hosts, rows, text = table("bob")
    f.check("a client sees its own hosts only", set(hosts) == {"old", "picky"} and set(rows) == {big, mid}, (list(hosts), list(rows)))
    f.check("and nothing that is not its business", not [w for w in ("alice", "bob", "uncut", "far-only", "nowhere", "private", '"level"', '"tasks"', *key.values()) if w in text], text)


def scenario_saguaro_no_switch(f):
    """A host that has a model, but does not load it for a request."""
    s, b = Saguaro(f, "s", ["big"]), Mock(f, "b", ["mid", "other"], "other")
    s.set(settle=False, capacity=True, unloaded=True, refuse="switch",
          installed={m: {"slots": 2, "context": 131072, "load_ms": 500} for m in ("big", "mid")})
    f.start_olla([saguaro_endpoint(s, 100, 0, ["big", "mid"]), endpoint(b, 50, 2, ["mid"])], proxy={"queue": QUEUE})

    def asked(model):
        before, start = s.stats()["requests"], time.monotonic()
        r = f.send([user(f"no switch {start}")], model)
        return host_and_status(r), s.stats()["requests"] - before, time.monotonic() - start, r

    def host():
        return next(e for e in get_json(f.port, "/internal/status/endpoints")[1]["endpoints"] if e["name"] == "s")

    known = lambda: {m: v["loaded"] for m, v in fleet_report(f)[1].items() if m in ("big", "mid")}

    def nobody_has_it():
        """Makes b drop the model, and waits until no host counts as having or loading it."""
        f.send([user("x")], "other")
        wait_for(lambda: known().get("mid") is False, 5, "nobody to have the model")

    for form in ("switch_1.4.4", "load_right", "switch"):
        nobody_has_it()
        s.set(settle=False, refuse=form)
        got = asked("mid")
        f.check(f"another host loads the model ({form})", got[:2] == (("b", 200), 1), got[:3])
    failures = {"its cards are reserved": {"status": 503, "error": {"code": "cards_held", "message": "x", "started": False}},
                "the same as 1.4.4 says it": {"status": 404, "error": {"type": "invalid_request_error", "saguaro_code": "ERR-5",
                    "message": "not now - cards held for testing by somebody until 23:45: a measurement; the model running stays as it is"}}}
    for name, fail in failures.items():
        nobody_has_it()
        s.set(settle=False, refuse="", fail=fail)
        got = asked("mid")
        f.check(f"{name}: another host answers", got[:2] == (("b", 200), 1), got[:3])
        nobody_has_it()
        r = f.send([user("go on")], "mid", path="/olla/proxy/v1/responses", previous_response_id="r1")
        f.check(f"{name}: a request that goes on from its answer gets its word", host_and_status(r) == ("s", fail["status"]) and fail["error"]["message"].encode() in r.body, (host_and_status(r), r.body[:200]))
        time.sleep(1.5)  # a report
        f.check(f"{name}: no load is expected there", not host().get("paused") and not host().get("coming_model"), host())
        nobody_has_it()
        s.set(settle=False, refuse="switch", fail=None)
        got = asked("mid")
        f.check(f"{name}: the host is asked again", got[:2] == (("b", 200), 1), got[:3])
    f.check("the first one is neither offline nor thought to load", "s" in f.healthy() and not host().get("paused") and not host().get("coming_model"), host())
    b.stop()
    wait_for(lambda: "b" not in f.healthy(), 20, "b offline")
    got = asked("mid")
    f.check("without another host the client is told at once", got[:2] == (("s", 409), 1) and got[2] < 2 and b"does not switch" in got[3].body, (got[:3], got[3].body))
    s.set(settle=False, refuse="load_right")
    got = asked("mid")
    f.check("nor does it wait when the key may not load models", got[:2] == (("s", 403), 1) and got[2] < 2 and b"model_load_not_allowed" in got[3].body, (got[:3], got[3].body))
    warned = [line for line in (f.dir / "olla.log").read_text().splitlines() if "may not load models, so" in line]
    f.check("the operator is warned about the key once", len(warned) == 1 and "WARN" in warned[0], warned)
    f.check("which is no fault of the host", "s" in f.healthy() and not host().get("coming_model"), host())
    s.set(settle=False, refuse="switch")
    got = asked("big")
    f.check("the loaded model still answers", got[:2] == (("s", 200), 1) and s.stats()["swaps"] == 0, (got[:3], s.stats()))

    wait_for(lambda: known().get("big"), 10, "the host's report")
    asked("mid")
    f.check("no load is expected after a refusal", known() == {"big": True, "mid": False}, known())
    time.sleep(2.1)  # sums are kept for two seconds
    recent = get_json(f.port, "/internal/stats/requests")[1]["recent"]
    got = sorted((r["model"], r["host"], r["end"] == "error", r["attempts"]) for r in recent if r["model"] != "other")
    f.check("each request is counted once, as an error only if the client got the refusal",
            got == [("big", "s", False, 1), *[("mid", "b", False, 2)] * 7, *[("mid", "s", True, 1)] * 5], recent)
    queue = get_json(f.port, "/internal/stats/queue")[1]
    f.check("and none as turned away by the queue", (queue["refused"], queue["given_up"]) == (0, 0), queue)


def scenario_saguaro_chats(f):
    """Hosts that say which chats they keep: a restart of Olla does not scatter them."""
    a, b, other = Saguaro(f, "a", ["m"], 4), Saguaro(f, "b", ["m"], 4), Mock(f, "other", ["x"], "x")
    for s in (a, b):
        s.set(settle=False, capacity=True, keeps_chats=True)
    endpoints = [saguaro_endpoint(a, 100, 1, ["m"]), saguaro_endpoint(b, 90, 0, ["m"]), endpoint(other, 80, 2, ["x"])]

    def start():
        f.start_olla([dict(e) for e in endpoints], proxy={"queue": QUEUE, "sticky_sessions": {
            "enabled": True, "key_sources": ["session_header", "conversation"], "return_to_priority": False}})

    def restart(meanwhile=lambda: None):
        f.close_streams()
        f.proc.send_signal(signal.SIGTERM)
        f.proc.wait(40)
        meanwhile()
        start()

    start()
    hold = f.send([user("holds a")], stream=True)
    chat, named = Chat(f, "kept chat"), {"X-Olla-Session-ID": "session-one"}
    got = hold.endpoint, chat.say().endpoint, f.send([user("named")], headers=named).endpoint
    f.check("chats start on b while a is full", got == ("a", "b", "b"), got)
    tags = b.last_request()["headers"].get("X-Saguaro-Chat-Tag", [""])[0].split(",")
    f.check("the host gets the names of the chat", len(tags) in (1, 2) and all(len(t) == 16 for t in tags), tags)
    r = f.send([user("not a chat name")], headers={"X-Saguaro-Chat-Tag": "0123456789abcdef"})
    sent = b.last_request()["headers"].get("X-Saguaro-Chat-Tag", [""])[0]
    f.check("a client cannot name one itself", "0123456789abcdef" not in sent, sent)
    f.send([user("x")], "x")
    sent = {k for k in other.last_request()["headers"] if k.lower().startswith("x-saguaro")}
    f.check("other backends are not told", not sent, sent)

    restart()
    r = chat.say()
    f.check("after a restart the chat is found on its host", (r.endpoint, r.sticky) == ("b", "hit"), (r.endpoint, r.sticky))
    r = f.send([user("named, but with another history")], headers=named)
    f.check("so is one known by its session only", (r.endpoint, r.sticky) == ("b", "hit"), (r.endpoint, r.sticky))
    got = f.send([user("a new one")]).endpoint
    f.check("new chats go by priority", got == "a", got)

    time.sleep(4.5)  # the end of a turn has to be in the list first
    r = chat.say()
    f.check("a chat that is still kept stays", (r.endpoint, r.sticky) == ("b", "hit"), (r.endpoint, r.sticky))
    time.sleep(2.5)  # a list from just after a turn proves nothing about it
    b.post("/_mock/chats", [])
    r = chat.say()
    f.check("one that its host has dropped goes by priority", (r.endpoint, r.sticky) == ("a", "miss"), (r.endpoint, r.sticky))

    kept = [{"tag": t, "model": "m", "tokens": 10, "at": 10, "where": "file"} for t in a.last_request()["headers"]["X-Saguaro-Chat-Tag"][0].split(",")]
    restart(lambda: (a.post("/_mock/chats", [], False), b.post("/_mock/chats", kept, False)))
    r = chat.say()
    f.check("a file does not outweigh the priority", r.endpoint == "a", r.endpoint)
    kept = [{**k, "tag": t} for k in kept[:1] for t in a.last_request()["headers"]["X-Saguaro-Chat-Tag"][0].split(",")]
    endpoints[1]["priority"] = 100
    endpoints[0]["max_active"] = 4
    restart(lambda: (a.post("/_mock/chats", [], False), b.post("/_mock/chats", kept, False)))
    r = chat.say()
    f.check("but decides between equals", r.endpoint == "b", r.endpoint)


def scenario_restart_slow_hosts(f):
    """The turns that come right after a restart find their hosts, although those take a while to say anything."""
    hosts = [Saguaro(f, n, ["m"], 8) for n in "abc"]
    for h in hosts:
        h.set(settle=False, capacity=True, keeps_chats=True)
    # Nothing answers at this address, which must hold up nobody.
    gone = {**saguaro_endpoint(hosts[0], 100, 0, ["m"]), "name": "gone", "url": f"http://127.0.0.1:{free_port()}"}
    endpoints = [{k: v for k, v in e.items() if k != "_models"} for e in [*(saguaro_endpoint(h, 100, 0, ["m"]) for h in hosts), gone]]

    def start():
        f.start_olla(endpoints, proxy={"queue": QUEUE, "sticky_sessions": {
            "enabled": True, "key_sources": ["session_header", "conversation"]}}, wait=False)

    def ready():
        wait_for(lambda: {"a", "b", "c"} <= f.healthy(), 15, "all to be healthy")
        time.sleep(3)

    def at_once(work):
        with ThreadPoolExecutor(len(work)) as pool:
            return [x.result() for x in [pool.submit(w) for w in work]]

    def listening():
        try:
            return get_json(f.port, "/internal/health")[0] == 200
        except OSError:
            return False

    start()
    ready()
    chats = [Chat(f, f"chat {i}") for i in range(12)]
    at_once([c.say for c in chats])
    f.close_streams()
    for slow in (0, 100, 400, 700):
        before = [r.endpoint for r in at_once([c.say for c in chats])]
        f.close_streams()
        for h in hosts:
            h.set(settle=False, slow_ms=slow)
        f.proc.send_signal(signal.SIGTERM)
        f.proc.wait(40)
        start()
        wait_for(listening, 10, "Olla to listen")
        began = time.monotonic()
        after = [r.endpoint for r in at_once([c.say for c in chats])]
        took = time.monotonic() - began
        f.close_streams()
        f.check(f"with {slow} ms for each answer every chat stays", before == after and len(set(before)) > 1, list(zip(before, after)))
        f.check(f"with {slow} ms nobody waits for long", took < 3.5, round(took, 1))
        began = time.monotonic()
        new = f.send([user(f"new, {slow}")])
        f.check(f"with {slow} ms a new chat waits for nothing", new.status == 200 and time.monotonic() - began < 0.5, (new.status, round(time.monotonic() - began, 2)))
        f.close_streams()
        for h in hosts:
            h.set(settle=False, slow_ms=0)
        ready()


def scenario_request_stats(f):
    """What requests do and took: from the host where it says so, and each client its own only."""
    s, old, b = Saguaro(f, "s", ["m"], 2), Saguaro(f, "old", ["o"], 2), Mock(f, "b", ["x"], "x")
    s.set(settle=False, request_state="paused")
    keys = {"alice": "alice-key-0123456789", "bob": "bob-key-0123456789"}
    names = ("s", "old", "b")
    f.start_olla(
        [saguaro_endpoint(s, 100, 2, ["m"]), saguaro_endpoint(old, 90, 2, ["o"]), endpoint(b, 80, 2, ["x"])], key=keys["alice"],
        clients=[{"name": n, "key": k, "keychain": {e: {"shared": True} for e in names}} for n, k in keys.items()])

    def report(who, path="/internal/stats/requests"):
        return get_json(f.port, path, headers=bearer(keys[who]))[1]

    held = {m: f.send([user("secret words")], m, stream=True, headers=bearer(keys["alice"])) for m in ("m", "o", "x")}
    f.check("all are answered", all(r.status == 200 for r in held.values()), held)
    state = lambda: {r["host"]: r["state"] for r in report("alice")["live"]}
    wait_for(lambda: state().get("s") == "paused", 6, "the host's word")
    f.check("a Saguaro says that a request is paused, for others the stream tells", state() == {"s": "paused", "old": "writing", "b": "writing"}, state())
    row = next(r for r in report("alice")["live"] if r["host"] == "s")
    f.check("with its numbers", (row["prompt_tokens"], row["cached_tokens"], row["write_tps"]) == (1000, 400, 12.5), row)
    f.check("another client sees nothing of it", not any(report("bob")[k] for k in ("live", "recent", "models", "tasks", "kept")), report("bob"))
    # The dashboard's own machine may read it without one, as all of the status API.
    got = [get_json(f.port, p, headers={"X-Forwarded-For": "203.0.113.9"})[0] for p in ("/internal/stats/requests", "/internal/stats/queue")]
    f.check("from elsewhere there is no answer without a key", got == [401, 401], got)
    f.close_streams()

    r = f.send([user("secret words")], "m", headers={**bearer(keys["bob"]), "X-Saguaro-Request-Id": "mine", "X-Request-ID": "mine"})
    sent = s.last_request()["headers"].get("X-Saguaro-Request-Id", [""])
    f.check("the host gets Olla's name for the attempt", len(sent) == 1 and sent[0] != "mine" and 16 < len(sent[0]) <= 64, sent)
    wait_for(lambda: "read_s" in report("bob")["recent"][0], 6, "the host's report of the end")
    time.sleep(2.1)  # sums are kept for two seconds
    got = report("bob")
    f.check("the record has the host's times", got["kept"] == 1 and got["recent"][0]["end"] == "answer"
            and got["recent"][0]["cached_from"] == "card" and "write_s" in got["recent"][0], got["recent"])
    f.check("no text of a chat is kept", "secret words" not in json.dumps([report("alice"), got]))


def scenario_return_to_priority(f):
    """A chat that began on a small host goes to the main one once that has the model and a place."""
    a, b = Saguaro(f, "a", ["m"], 4), Saguaro(f, "b", ["m"], 2)
    about = {"slots": 4, "context": 131072}
    a.set(settle=False, capacity=True, unloaded=True, installed={"m": {**about, "extra": {"read_tps": 3000, "write_tps": 60}}})
    b.set(settle=False, capacity=True, installed={"m": {**about, "slots": 2, "extra": {"read_tps": 500, "write_tps": 20}}})
    f.start_olla([saguaro_endpoint(a, 100, 0, ["m"]), saguaro_endpoint(b, 60, 0, ["m"])], proxy={"queue": QUEUE})
    chat = Chat(f, "displaced chat")
    got = chat.say().endpoint, chat.say().endpoint
    f.check("a chat stays while the main host would have to load", got == ("b", "b") and a.stats()["loads"] == 0, got)
    a.set(unloaded=False, refuse="busy")
    r = chat.say()
    f.check("it stays when the main host declines", (r.endpoint, r.sticky) == ("b", "hit"), (r.endpoint, r.sticky))
    a.set(refuse="")
    r = chat.say()
    f.check("it goes to the main host once that has the model", (r.endpoint, r.sticky) == ("a", "repin"), (r.endpoint, r.sticky))
    a.set(busy=4)
    r = f.send([user("another one")])
    f.check("others use the small host while it is full", r.endpoint == "b", r.endpoint)
    a.set(busy=0)
    hosts, sticky, _ = run_turns(chat, 2)
    f.check("and the chat stays", set(hosts) == {"a"} and set(sticky) == {"hit"}, (hosts, sticky))


def scenario_join(f):
    """Hosts with a lower priority share the load once the main one is half full."""
    a, b, c = Saguaro(f, "a", ["m"], 6), Saguaro(f, "b", ["m"], 2), Saguaro(f, "c", ["m"], 2)
    for s in (a, b, c):
        s.set(settle=False, capacity=True)
    f.start_olla([saguaro_endpoint(a, 100, 0, ["m"]), saguaro_endpoint(b, 60, 0, ["m"], join_at_percent=50, return_to_priority=False),
                  saguaro_endpoint(c, 50, 0, ["m"], join_at_percent=50)], proxy={"queue": QUEUE})

    def hold(n):
        return [f.send([user(f"join {time.monotonic()}")], stream=True).endpoint for _ in range(n)]

    got = hold(3)
    f.check("the main host is filled to the mark first", got == ["a"] * 3, got)
    stays, returns = Chat(f, "stays"), Chat(f, "returns")
    r = stays.say()
    f.check("the next chat begins on the first one that joins", r.endpoint == "b", r.endpoint)
    # b and c have a second place each, which waits for the main host to be full.
    got = hold(6)
    f.check("then the emptiest gets the next, and no second place yet", got == ["b", "c", "a", "a", "a", "b"], got)
    f.close_streams()
    time.sleep(2.5)
    got = hold(3)
    f.check("back below the mark it is the main host again", got == ["a"] * 3, got)
    b_full = hold(1)
    r = returns.say()
    f.check("both have joined", (b_full, r.endpoint) == (["b"], "c"), (b_full, r.endpoint))
    f.close_streams()
    time.sleep(2.5)
    got = [(r.endpoint, r.sticky) for r in (stays.say(), returns.say())]
    f.check("a chat stays where the host keeps its chats, and goes back from the other", got == [("b", "hit"), ("a", "repin")], got)


def scenario_join_places(f):
    """A host that joins fills up one place at a time: its second waits for the main one."""
    a, b = Saguaro(f, "a", ["m"], 8), Saguaro(f, "b", ["m"], 2)
    for s in (a, b):
        s.set(settle=False, capacity=True)
    f.start_olla([saguaro_endpoint(a, 100, 0, ["m"]),
                  saguaro_endpoint(b, 50, 0, ["m"], join_at_percent=50, return_to_priority=False)], proxy={"queue": QUEUE})

    def hold(n):
        return [f.send([user(f"join {time.monotonic()}")], stream=True).endpoint for _ in range(n)]

    got = hold(4)
    f.check("the main host takes the first half of itself", got == ["a"] * 4, got)
    r = f.send([user("the fifth")], stream=True)
    f.check("at the mark the other takes its first place", r.endpoint == "b", r.endpoint)
    got = hold(4)
    f.check("its second place waits while the main one has room", got == ["a"] * 4, got)
    r = f.send([user("the last")], stream=True)
    f.check("and takes it once the main one is full", r.endpoint == "b", r.endpoint)


def scenario_classes(f):
    """Three classes of hosts: the fast ones take every chat first, the slow ones join once
    those before them are half full, and a class never leaves a request with nowhere to go."""
    a, b, c = Saguaro(f, "a", ["m"], 2), Saguaro(f, "b", ["m"], 2), Saguaro(f, "c", ["m"], 4)
    for s in (a, b, c):
        s.set(settle=False, capacity=True)
    f.start_olla([saguaro_endpoint(a, None, 2, ["m"], load_class="all-first"),
                  saguaro_endpoint(b, None, 2, ["m"], load_class="normal"),
                  saguaro_endpoint(c, None, 4, ["m"], load_class="rear-loaded")], proxy={"queue": QUEUE})

    named = {e["name"]: e.get("load_class") for e in get_json(f.port, "/internal/status/endpoints")[1]["endpoints"]}
    f.check("status names the class of each host", named == {"a": "all-first", "b": "normal", "c": "rear-loaded"}, named)

    def hold(n):
        return [f.send([user(f"class {time.monotonic()}")], stream=True).endpoint for _ in range(n)]

    got = hold(4)
    f.check("the fast host takes both of its places before the next class begins", got == ["a", "a", "b", "b"], got)
    r = f.send([user("the fifth")], stream=True)
    f.check("the rear-loaded host joins once those before it are half full", r.endpoint == "c", r.endpoint)
    got = hold(2)
    f.check("and then takes what is left while the others are full", got == ["c", "c"], got)
    f.close_streams()

    # Rule 2: a class never makes a request wait. With the fast ones full the request goes to
    # the slow ones at once, rather than waiting for a place to open.
    hold(4)
    slow = Later(f, [user("only the slow ones")])
    got = slow.result(20)
    f.check("a request goes at once to a class that waits for those before it", got == ("c", 200), got)
    f.close_streams()


def scenario_saguaro_reports(f):
    """What a newer Saguaro says about its models and refusals, beside an older one."""
    GIB = 1 << 30
    about = {"slots": 4, "context": 1000}
    always = {"abilities": {"images": True, "tools": False, "thinking": "always"}, "read_tps": 2000, "write_tps": 40, "params_active": "3B", "family": "fam"}
    a, b, old = Saguaro(f, "a", ["deep"]), Saguaro(f, "b", ["quick"]), Saguaro(f, "old", ["quick"])
    a.set(settle=False, capacity=True, count_tokens=True, strict_context=True, context=1000,
          installed={"deep": {**about, "extra": always, "aliases": ["nick"]}},
          extra={"priority_range": [0, 9], "hardware": {"cards": [{"name": "card", "vram_total": 16 * GIB, "vram_used": 8 * GIB, "vram_other": GIB}]}})
    b.set(settle=False, capacity=True, context=4000, installed={"quick": {
        **about, "context": 4000, "extra": {"abilities": {"images": False, "tools": True, "thinking": "switchable"}}}})
    ranking = "ranking: [[deep, quick]]\ntasks: {chat: deep}\nlacks: {vision: [deep]}\n"
    f.start_olla([saguaro_endpoint(a, 100, 0, ["deep"]), saguaro_endpoint(b, 90, 0, ["quick"]), saguaro_endpoint(old, 80, 2, ["quick"])],
                 model_ranking_file=ranking_file(f, ranking), translators={"anthropic": {"enabled": True, "passthrough_enabled": True}})

    def ask(model="chat", content=None, **kw):
        return f.send([user(content or f"a new chat {time.monotonic()}")], model, **kw)

    image = [{"type": "image_url", "image_url": {"url": "data:image/png;base64,AAAA"}}]
    got = ask().endpoint, ask(content=image).endpoint
    f.check("the host's word on pictures beats the list", got == ("a", "a"), got)
    got = ask(tools=[{"type": "function", "function": {"name": "x"}}]).endpoint
    f.check("tools go to a model that calls them", got == "b", got)
    got = ask(chat_template_kwargs={"enable_thinking": False}).endpoint, ask(reasoning_effort="none").endpoint
    f.check("no thinking goes to a model that can do without", got == ("b", "b"), got)

    r = ask("nick", "word " * 900)
    f.check("too long everywhere else, the refusal is passed on", (r.endpoint, r.status) == ("a", 400) and b"context_length_exceeded" in r.body, (host_and_status(r), r.body))
    r = ask("chat", "word " * 1200)
    f.check("a longer request goes where it fits", (r.endpoint, r.status) == ("b", 200), (host_and_status(r), r.body))
    r = f.send([user("x" * 400)], "deep", path="/olla/anthropic/v1/messages/count_tokens")
    asked = json.loads(r.body)["input_tokens"]
    size = len(json.dumps({"model": "deep", "messages": [user("x" * 400)], "stream": False, "max_tokens": 64}))
    f.check("the host counts tokens", r.status == 200 and abs(asked - size // 4) <= 8, (asked, size // 4))

    a.set(settle=False, fail={"status": 500, "error": {"message": "x", "started": False}})
    got = host_and_status(ask())
    f.check("a request that was not started goes elsewhere", got == ("b", 200), got)
    a.set(settle=False, fail={"status": 500, "error": {"message": "x", "started": True}})
    got = host_and_status(ask())
    f.check("one that was is not repeated", got == ("a", 500), got)
    a.set(settle=False, fail={"status": 503, "error": {"message": "the engine said nothing for 600 s and used no CPU, disk or GPU in that time, so it was "
          "stuck and has been ended", "type": "server_error", "code": "model_loading", "saguaro_code": "ERR-7"}})
    got = host_and_status(ask())
    f.check("nor one that may have been, as an older host does not say", got == ("a", 503), got)
    a.set(settle=False, fail={"status": 404, "error": {"code": "model_not_found", "message": "x"}})
    got = host_and_status(ask())
    f.check("nor does a missing model make the host unhealthy", got == ("b", 200) and "a" in f.healthy(), got)

    a.set(settle=False, fail=None, waiting=True)
    r = ask(stream=True)
    f.check("comments of a waiting stream pass", r.endpoint == "a" and b": saguaro waiting" in r.resp.read(60), r.endpoint)
    r.close()
    a.set(settle=False, waiting=False)

    a.set(extra={"error": {"code": "no_vram", "message": "no room", "at": time.time()}, "blocked": {"reason": "cards_in_use", "message": "busy cards"}}, status="unloaded", unloaded=True)
    host = next(e for e in get_json(f.port, "/internal/status/endpoints")[1]["endpoints"] if e["name"] == "a")
    f.check("the status shows what the host says", host.get("paused") == "blocked" and host["host"]["blocked"]["reason"] == "busy cards"
            and host["host"]["error"]["message"] == "no room", host)
    page = get_json(f.port, "/internal/status/models?detailed=true")[1]
    f.check("and what its models can do", '"thinking": "always"' in json.dumps(page) and '"read_tps": 2000' in json.dumps(page), page)


def listed_models(f):
    return {m["id"] for m in get_json(f.port, "/olla/proxy/v1/models")[1]["data"]}


def ranking_file(f, content):
    """Replaces the file in one step, as an editor would."""
    path = f.dir / "ranking.yaml"
    new = f.dir / "ranking.new"
    new.write_text(content)
    new.rename(path)
    return str(path)


def ranking_status(f):
    return get_json(f.port, "/internal/status/endpoints")[1]["model_ranking"]


def scenario_ranking(f):
    models = ["Big", "Mid", "Mid-Text", "Small"]
    a, b, c = Mock(f, "a", models, "Small"), Mock(f, "b", models, "Big"), Mock(f, "c", models)
    good = "ranking: [Big, [Mid-Text, Mid], Small]\ntasks: {coding: Mid-Text, chat: Small}\nlacks: {vision: [Mid-Text]}\n"
    f.start_olla([endpoint(a, 100, 2, models), endpoint(b, 90, 2, models), endpoint(c, 80, 2, models)],
                 model_ranking_file=ranking_file(f, good))
    image = {"role": "user", "content": [{"type": "image_url", "image_url": {"url": "data:image/png;base64,AAAA"}}]}

    def ask(model, *messages, **kw):
        r = f.send(messages or [user(f"ask {model} {time.monotonic()}")], model, **kw)
        return r.endpoint, r.model

    listed = {m["id"] for m in get_json(f.port, "/olla/proxy/v1/models")[1]["data"]}
    f.check("tasks are listed", {"coding", "chat"} <= listed, listed)
    got = ask("chat"), ask("coding")
    f.check("the nearest loaded model answers", got == (("a", "Small"), ("b", "Big")), got)
    got = ask("coding", path=ANTHROPIC)
    f.check("on the Anthropic route too", got == ("b", "Big"), got)
    chat = Chat(f, "a coding chat", "coding")
    chat.say()
    for i in range(1 if b.stats()["in_flight"] else 2):
        f.send([user(f"fill {i}")], "Big", stream=True)
    got = ask("coding", image)
    f.check("a new load is of the named level, and can see", got == ("c", "Mid"), got)
    f.close_streams()
    time.sleep(2.5)
    got = ask("coding")
    f.check("then the nearer one answers", got == ("c", "Mid"), got)
    r = chat.say()
    f.check("while a chat keeps its model", (r.endpoint, r.model) == ("b", "Big"), (r.endpoint, r.model))
    f.check("nothing was swapped", total_swaps(a, b, c) == 0, [m.stats() for m in (a, b, c)])

    ranking_file(f, good.replace("coding: Mid-Text", "coding: Small, agentic: Big"))
    wait_for(lambda: "agentic" in ranking_status(f)["tasks"], 10, "the new ranking")
    got = ask("agentic"), ask("coding")
    f.check("a changed file takes effect", got == (("b", "Big"), ("a", "Small")), got)
    r = chat.say()
    f.check("and spares running chats", (r.endpoint, r.model) == ("b", "Big"), (r.endpoint, r.model))
    ranking_file(f, "ranking: [Big]\ntasks: {coding: Nothing}\n")
    wait_for(lambda: ranking_status(f).get("error"), 10, "the bad ranking to be noticed")
    got = ranking_status(f)["error"], ask("coding")
    f.check("a bad file is reported and not used", "Nothing" in got[0] and got[1] == ("a", "Small"), got)
    f.check("and logged once", (f.dir / "olla.log").read_text().count("keeping the last good one") == 1)


def scenario_soonest(f):
    """An urgent request goes to the host that would give the first word soonest, and says so."""
    # a takes a second to give the first word, b a twentieth of it. a is of the higher standing
    # and holds two at a time, so four at a time put two on each.
    slow, quick = Saguaro(f, "a", ["m"], 2, tps=3, chunks=6), Saguaro(f, "b", ["m"], 2, tps=60, chunks=6)
    for host in (slow, quick):
        host.set(settle=False, capacity=True, request_state="real")
    f.start_olla([saguaro_endpoint(slow, 100, 2, ["m"]), saguaro_endpoint(quick, 90, 2, ["m"])],
                 proxy={"queue": QUEUE, "rank_routing": {"enabled": True, "rank_header": "X-Test-Rank", "default_rank": 5}})

    def counts():
        seen = {}
        for row in get_json(f.port, "/internal/stats/requests")[1].get("recent", []):
            # A request of before the host said what it had read of the prompt measures nothing.
            if row.get("cached_tokens") is None:
                continue
            seen[row["host"]] = seen.get(row["host"], 0) + 1
        return seen

    def ask(rank, path=OPENAI):
        # The prompt has to be longer than the 400 tokens a Saguaro says it read from its own
        # cache, or there is nothing of it left to measure the reading by.
        return f.send([{"role": "system", "content": LONG_SYSTEM}, user(f"soon {time.monotonic()}")],
                      "m", stream=True, path=path, headers={"X-Test-Rank": str(rank)})

    # Each host needs five requests of its own before anything can be said about how soon it
    # answers, and the order of the day is a, so the warm-up asks at the standing of the day.
    for _ in range(8):
        if counts().get("a", 0) >= 5 and counts().get("b", 0) >= 5:
            break
        begun = [threading.Thread(target=lambda i=i: ask(5).drain(), daemon=True) for i in range(4)]
        for t in begun:
            t.start()
        for t in begun:
            t.join(30)

    def rank_nine(path=OPENAI):
        r = ask(9, path)
        return r.endpoint, r.headers.get("X-Olla-Routing-Reason"), r.drain()

    host, reason, _ = rank_nine()
    f.check("the urgent request goes to the host that would answer soonest", host == "b", (host, counts()))
    f.check("and the answer says why", (reason or "").startswith("soonest_first_token:"), reason)
    host, reason, _ = rank_nine(ANTHROPIC)
    f.check("on the Anthropic route too", host == "b" and (reason or "").startswith("soonest_first_token:"), (host, reason))
    r = ask(5)
    host, reason = r.endpoint, r.headers.get("X-Olla-Routing-Reason")
    f.check("a request of the standing of the day goes by the order", host == "a" and not (reason or "").startswith("soonest"), (host, reason))
    r.drain()

    # A host that has yet to load the model is not chosen for how quick its reading was.
    quick.set(settle=False, unloaded=True)
    time.sleep(3)
    host, reason, _ = rank_nine()
    f.check("one that must load the model is left alone", host == "a" and not (reason or "").startswith("soonest"), (host, reason))
    quick.set(settle=False, unloaded=False)
    time.sleep(3)
    host, reason, _ = rank_nine()
    f.check("and it takes the request once it holds the model", host == "b", (host, reason))


def scenario_dashboard(f):
    """A proxy that has logged a visitor in opens the dashboard for them, and nothing else."""
    a = Mock(f, "a", ["m"], "m")
    viewer, client = "viewer-key-0123456789", "client-key-0123456789"
    (f.dir / "viewer.key").write_text(viewer + "\n")
    hold = f.dir / "a.hold"
    f.start_olla(
        [endpoint(a, 100, 2, ["m"], reserved_slots=1, hold_files=[str(hold)])], key=client, proxy={"queue": QUEUE},
        clients=[{"name": "alice", "key": client, "max_concurrent": 3, "keychain": {"a": {"shared": True}}}],
        dashboard={"enabled": True, "title": "Test fleet", "viewer_key_file": str(f.dir / "viewer.key"),
                   "access_policy": {"allowed_cidrs": ["127.0.0.0/8"], "allowed_hosts": ["localhost"]},
                   "links": [{"name": "Host A", "url": "https://host-a.example", "endpoint": "a"}]},
        model_ranking_file=ranking_file(f, "ranking: [m]\ntasks: {coding: m}\n"))
    proxied = {"Host": "models.example", "X-Forwarded-For": "203.0.113.9"}

    def ask(path, method="GET", **headers):
        conn = http.client.HTTPConnection("127.0.0.1", f.port, timeout=10)
        body = json.dumps({"model": "m", "messages": [user("hi")]}) if method == "POST" else None
        conn.request(method, path, body, {**proxied, "Content-Type": "application/json", **{k.replace("_", "-"): v for k, v in headers.items()}})
        resp = conn.getresponse()
        data = resp.read()
        conn.close()
        return resp.status, data

    pages = ["/internal/ui/", "/internal/ui/settings.json", "/internal/status", "/internal/status/endpoints", "/internal/status/models",
             "/internal/stats/queue", "/internal/stats/requests", "/internal/stats/sticky", "/internal/stats/translators", "/internal/process"]
    # A binary built without the page answers 503 for it, which is past the check too.
    got = {p: ask(p, X_Olla_Viewer_Key=viewer)[0] for p in pages}
    f.check("the viewer key opens the dashboard and its data", set(got.values()) <= {200, 503}, got)
    status, page = ask("/internal/ui/", X_Olla_Viewer_Key=viewer)
    f.check("the page has its own name from the start", status == 503 or b"<title>Test fleet</title>" in page, page[:400])
    for what, headers in (("no key", {}), ("a wrong key", {"X_Olla_Viewer_Key": "wrong-key-0123456789"}),
                          ("the viewer key as a client's", {"Authorization": f"Bearer {viewer}"})):
        got = {p: ask(p, **headers)[0] for p in pages}
        f.check(f"{what} does not", set(got.values()) <= {401, 403}, got)
    got = {p: ask(p, "POST", X_Olla_Viewer_Key=viewer)[0] for p in pages}
    f.check("nor does it write", set(got.values()) == {403}, got)
    others = [OPENAI, ANTHROPIC, "/olla/proxy/v1/models", "/olla/models", "/internal/metrics", "/internal/stats/models", "/version"]
    got = {(p, m, bool(h)): ask(p, m, X_Olla_Viewer_Key=viewer, **h)[0] for p in others for m in ("GET", "POST") for h in ({}, bearer(client))}
    f.check("it opens nothing else, even beside a client's key", set(got.values()) == {403}, got)

    hold.write_text("a private reason")
    data = lambda path, **h: json.loads(ask(path, **h)[1])
    wait_for(lambda: data("/internal/status/endpoints", X_Olla_Viewer_Key=viewer)["endpoints"][0].get("holds"), 5, "the hold")
    ours, theirs = data("/internal/status/endpoints", X_Olla_Viewer_Key=viewer), ask("/internal/status/endpoints", **bearer(client))[1].decode()
    f.check("a viewer sees hold, models and ranking", ours["endpoints"][0]["paused"] == "held" and ours["model_ranking"]["tasks"] == {"coding": "m"}
            and ours["endpoints"][0]["loaded_models"][0]["model"] == "m", ours)
    leaked = [w for w in ("private reason", "a.hold", "model_ranking", "host-a.example", "ranking.yaml") if w in theirs]
    f.check("a client does not", '"paused":"held"' in theirs and not leaked, (leaked, theirs))
    f.check("the key is not logged", viewer not in (f.dir / "olla.log").read_text())


def scenario_machine_pages(f):
    """Each own Saguaro can be used through the dashboard's address, without any setting for it."""
    s, other = Saguaro(f, "s", ["m"], 2), Mock(f, "other", ["n"], "n")
    f.start_olla([saguaro_endpoint(s, 100, 0, ["m"]), endpoint(other, 50, 1, ["n"])], proxy={"queue": QUEUE},
                 dashboard={"enabled": True, "access_policy": {"allowed_cidrs": ["127.0.0.0/8"], "allowed_hosts": ["localhost"]}})
    here = f"http://127.0.0.1:{f.port}"

    def ask(path, method="GET", **headers):
        conn = http.client.HTTPConnection("127.0.0.1", f.port, timeout=10)
        conn.request(method, path, "{}" if method == "POST" else None, {"Content-Type": "application/json", **{k.replace("_", "-"): v for k, v in headers.items()}})
        resp = conn.getresponse()
        data = resp.read()
        conn.close()
        return resp.status, data

    pages = lambda: {e["name"]: e.get("page") for e in get_json(f.port, "/internal/status/endpoints")[1]["endpoints"]}
    f.check("only the Saguaro has a page", pages() == {"s": "/s/", "other": None}, pages())
    got = ask("/s/health", Referer=here + "/s/")
    f.check("its data come through", got[0] == 200 and got[1] == ask("/s/health", Sec_Fetch_Site="same-origin")[1], got)
    got = ask("/s/models/load", "POST", Origin="http://evil.example")[0], ask("/s/health")[0], ask("/s/health", X_Forwarded_For="203.0.113.9", Referer=here + "/s/")[0]
    f.check("not for other sites, nor past a proxy's login", got == (403, 403, 404), got)

    start = time.monotonic()
    r = f.send([user("on the host's own page")], "m", stream=True, path="/s/v1/chat/completions", headers={"Origin": here})
    first = r.resp.read1(200)
    f.check("a chat there streams", r.status == 200 and len(first) > 0 and time.monotonic() - start < 5, (r.status, first[:80]))
    f.check("and is seen as somebody else's", wait_for(lambda: next(e for e in queue_stats(f)["endpoints"] if e["name"] == "s").get("others") == 1, 10, "it to be counted") is not None)

    f.change(lambda c: c["discovery"]["static"]["endpoints"][0].update(name="renamed"))
    wait_for(lambda: pages().get("renamed") == "/renamed/", 15, "the new name")
    got = ask("/renamed/health", Referer=here)[0], ask("/s/health", Referer=here)[0]
    f.check("a changed name counts at once", got == (200, 404), got)

    start = time.monotonic()
    f.proc.terminate()
    f.proc.wait(40)
    took, errors = time.monotonic() - start, [line for line in (f.dir / "olla.log").read_text().splitlines() if '"ERROR"' in line]
    f.check("an open page does not hold up a restart", took < 3 and not errors, (took, errors))


def unable_host(f, state):
    """Nobody waits for a host whose load failed or whose engine ended, with nothing loaded."""
    def models(*names):
        return {m: {"slots": 2, "context": 131072, "load_ms": 300} for m in names}

    a, b, old = (Saguaro(f, n, [m]) for n, m in (("a", "big"), ("b", "mid"), ("old", "small")))
    a.set(settle=False, capacity=True, installed=models("big", "mid", "only-a"))
    b.set(settle=False, capacity=True, installed=models("big", "mid"))
    f.start_olla([saguaro_endpoint(a, 100, 0, ["big", "mid", "only-a"]), saguaro_endpoint(b, 90, 0, ["big", "mid"]), saguaro_endpoint(old, 80, 0, ["small"])],
                 proxy={"queue": QUEUE, "sticky_sessions": {"enabled": True}, "model_affinity": {"swap_protect": "1s"}},
                 model_ranking_file=ranking_file(f, "ranking: [big, mid, small]\ntasks: {coding: mid, best: big, chat: small}\n"))

    def shown(name):
        return next(e for e in get_json(f.port, "/internal/status/endpoints")[1]["endpoints"] if e["name"] == name)

    def timed(model):
        later = Later(f, [user(f"{model} {time.monotonic()}")], model=model, stream=False)
        return *later.result(25), round(getattr(later, "took", 99), 1)

    chat = Chat(f, f"a chat of before it was {state}", "best")
    first = chat.say().endpoint
    f.close_streams()
    a.set(settle=False, status=state)
    old.set(settle=False, status="failed")
    for after, label in ((0, "at once"), (4, "once that is known"), (12, "and later")):
        time.sleep(after)
        got = {m: timed(m) for m in ("coding", "mid", "chat", "big")}
        f.check(f"another host answers {label}", first == "a" and all(g[:2] == ("b", 200) and g[2] < 4 for g in got.values()), (first, got))
        got = {m: timed(m) for m in ("only-a", "small")}
        f.check(f"a model that only such a host has is refused {label}", got["only-a"][1] == 503 and got["only-a"][2] < 3, got)
        f.check(f"or answered by a better one {label}", got["small"][:2] == ("b", 200) and got["small"][2] < 3, got)
    got = chat.say()
    f.check("a chat that was there goes on elsewhere", (got.endpoint, got.status) == ("b", 200), (got.endpoint, got.status))
    f.close_streams()
    f.check("the status says so", [shown(n).get("paused") for n in ("a", "old")] == ["failed"] * 2, [shown(n) for n in ("a", "old")])
    for host in (a, old):
        host.set(settle=False, status="ok")
    wait_for(lambda: not any(shown(n).get("paused") or shown(n)["status"] != "healthy" for n in ("a", "old")), 15, "them to be back")
    f.check("once it works again it is used again", timed("only-a")[:2] == ("a", 200), shown("a"))


def scenario_load_failed(f):
    """The server is there only to say that the load failed, and its /health answers 503."""
    unable_host(f, "failed")


def scenario_engine_gone(f):
    """The server is up and healthy, and only its /capacity says that there is no engine."""
    unable_host(f, "dead")


def scenario_no_room_on_the_card(f):
    """A Saguaro of 1.4.5-beta.3 says that there is no room on its card for a conversation,
    before any header, while the model is loaded. Another host is asked at once, and nothing is
    concluded from the words: no load is expected, and the host keeps its health."""
    about = {"slots": 4, "context": 4000}
    a, b = Saguaro(f, "a", ["m"]), Saguaro(f, "b", ["m"])
    for host in (a, b):
        host.set(settle=False, capacity=True, installed={"m": about})
    f.start_olla([saguaro_endpoint(a, 100, 0, ["m"]), saguaro_endpoint(b, 90, 0, ["m"])])

    def ask(stream=False):
        return f.send([user(f"a chat {time.monotonic()}")], stream=stream)

    def refuse(code, started):
        a.set(settle=False, fail={"status": 503, "retry_after": "5", "error": {
            "code": code, "started": started, "retryable": True, "message": f"what {code} means, in words"}})

    before = a.stats()
    refuse("model_loading", False)
    got = host_and_status(ask())
    f.check("no room on the card goes to another host", got == ("b", 200), got)
    got = host_and_status(ask(stream=True))
    f.check("the same for a stream", got == ("b", 200), got)
    f.close_streams()
    after = a.stats()
    f.check("and nothing is expected of the host that refused", after["loads"] == before["loads"] and after["swaps"] == before["swaps"],
            (before, after))
    f.check("it keeps its health and takes no hold", "a" in f.healthy(), sorted(f.healthy()))

    refuse("model_loading", True)
    got = host_and_status(ask())
    f.check("one that came after the start is not repeated", got == ("a", 503), got)
    refuse("engine_crashed", False)
    got = host_and_status(ask())
    f.check("nor one that says its engine crashed", got == ("a", 503), got)

    a.set(settle=False, fail=None)
    got = host_and_status(ask())
    f.check("once it has room again it is used again", got == ("a", 200), got)


def scenario_listed_models(f):
    """What can be used is what the hosts report. Names in a file add nothing to it."""
    a, b = Mock(f, "a", ["big", "mid"], "big"), Mock(f, "b", ["other", "mid"], "other")
    f.start_olla([endpoint(a, 100, 1, ["big"]), endpoint(b, 50, 1, ["other"])], listing="2s",
                 model_ranking_file=ranking_file(f, "ranking: [ghost, big, mid, other]\ntasks: {best: ghost, talk: other, only-big: big}\n"))

    def lists():
        catalogue = [m["name"] for m in get_json(f.port, "/internal/status/models?catalogue=true")[1]["catalogue"]["models"]]
        unified = [m["id"] for m in get_json(f.port, "/olla/models")[1]["data"]]
        return sorted(catalogue), sorted(unified), sorted(listed(f))

    got = lists()
    f.check("a name that only a file has is in no list", "ghost" not in str(got) and got[0] == ["big", "mid", "other"], got)
    f.check("nor is a task that nothing can answer", "best" not in got[2] and {"talk", "only-big"} <= set(got[2]), got[2])
    b.stop()
    wait_for(lambda: f.healthy() == {"a"}, 20, "b to be missed")
    time.sleep(4)  # two more readings of the lists
    f.check("a host that is only off keeps its models", lists()[0] == ["big", "mid", "other"], lists())
    f.change(lambda c: c["discovery"]["static"]["endpoints"].pop())
    wait_for(lambda: "other" not in str(lists()), 15, "its model to go", seen=lists)
    f.check("one that is removed takes them along", lists()[0] == ["big", "mid"], lists())


def scenario_remembered_models(f):
    """After a start the models of a host that is off are known from before."""
    a, s = Mock(f, "a", ["m"], "m"), Saguaro(f, "s", ["big"])
    s.set(settle=False, capacity=True, installed={"big": {"slots": 2, "context": 4096, "aliases": ["big-too"]}, "spare": {"slots": 2, "context": 4096},
                                                  "secret": {"slots": 2, "context": 4096}})
    keys = {"alice": "alice-key-0123456789", "bob": "bob-key-0123456789"}
    clients = [{"name": "alice", "key": keys["alice"], "keychain": {"a": {"shared": True}, "s": {"shared": True}}},
               {"name": "bob", "key": keys["bob"], "keychain": {"a": {"shared": True}}}]
    hidden = {"model_filter": {"exclude": ["secret"]}}

    def start(*endpoints):
        for e in endpoints:
            e.pop("_models", None)
        f.start_olla(list(endpoints), wait=False, listing="2s", clients=clients)
        wait_for(lambda: f.healthy() >= {"a"}, 10, "the gateway to listen")

    def hosts():
        catalogue = get_json(f.port, "/internal/status/models?catalogue=true")[1]["catalogue"]
        marks = {m["name"]: {h["name"]: k["state"] for h, k in zip(catalogue["hosts"], m["marks"])} for m in catalogue["models"]}
        return marks, {h["name"]: h.get("models_from") for h in catalogue["hosts"]}

    def ask(model, who="alice", path="/olla/proxy/v1/chat/completions"):
        began = time.monotonic()
        r = f.send([user("hello")], model, path=path, headers=bearer(keys[who]))
        return r.status, r.headers.get("Retry-After"), time.monotonic() - began, r.body.decode()

    def stop(how=signal.SIGTERM):
        f.proc.send_signal(how)
        f.proc.wait(40)

    start(endpoint(a, 100, 2, ["m"]), saguaro_endpoint(s, 90, 2, [], **hidden))
    wait_for(lambda: "spare" in hosts()[0], 15, "the list of s")
    f.check("one that has answered is not from before", hosts()[1] == {"a": None, "s": None}, hosts()[1])
    stop()
    saved = (f.dir / "olla-history" / "hosts-v1.json")
    f.check("the list is saved for its owner alone, without addresses", saved.stat().st_mode & 0o777 == 0o600 and str(s.port) not in saved.read_text(), saved.read_text())
    s.stop()

    start(endpoint(a, 100, 2, ["m"]), saguaro_endpoint(s, 90, 2, [], **hidden))
    marks, seen = hosts()
    f.check("the models of the host that is off are listed", marks.get("big", {}).get("s") == marks.get("spare", {}).get("s") == "offline", marks)
    f.check("and marked as from before", seen["a"] is None and seen["s"], seen)
    for name in ("big", "big-too", "spare"):
        for path in ("/olla/proxy/v1/chat/completions", ANTHROPIC):
            status, retry, took, text = ask(name, path=path)
            f.check(f"{name} at {path}: come back later", status == 503 and retry and took < 6 and "off" in text, (status, retry, took, text))
    status, retry, took, text = ask("big")
    f.check("once the host was looked for, that is said at once", status == 503 and took < 1, (status, took, text))
    got = [ask(n, "bob") for n in ("big", "none")]
    f.check("who may not use the host learns nothing", [g[:2] for g in got] == [(404, None)] * 2 and got[0][3].replace("big", "X") == got[1][3].replace("none", "X"), got)
    stop(signal.SIGKILL)

    start(endpoint(a, 100, 2, ["m"]), saguaro_endpoint(s, 90, 2, [], **hidden))
    s.start()
    s.set(settle=False, capacity=True, installed={"big": {"slots": 2, "context": 4096}})
    wait_for(lambda: ask("big")[0] == 200, 30, "s to be used again")
    wait_for(lambda: "spare" not in hosts()[0], 15, "what it no longer has to go")
    f.check("what it says now counts", hosts()[1]["s"] is None, hosts())
    wait_for(lambda: "spare" not in saved.read_text(), 20, "that to be saved without a stop")
    stop()
    s.stop()

    clients[0]["keychain"].pop("s")
    start(endpoint(a, 100, 2, ["m"]))
    f.check("one that is no longer configured is not known", "big" not in hosts()[0] and ask("big")[0] == 404, hosts())
    stop()
    f.check("and is forgotten", "big" not in saved.read_text(), saved.read_text())


class PlainHost:
    """A server that knows nothing but its models, and says 404 to others. Its list may take a while."""

    def __init__(self, name, models, port=None):
        self.name, self.models, self.list_takes, self.asked = name, list(models), 0, []
        self.lists = True  # or it says that it has no such address
        self.port = port or free_port()
        self.start()

    def start(self):
        host = self

        class Handler(http.server.BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def answer(self, status, body):
                body = json.dumps(body).encode()
                self.send_response(status)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                with contextlib.suppress(OSError):  # a gateway that was stopped does not wait for it
                    self.wfile.write(body)

            def do_GET(self):
                if self.path != "/v1/models":
                    return self.answer(200, {"status": "ok"})
                time.sleep(host.list_takes)
                if not host.lists:
                    return self.answer(404, {"error": {"message": "not here"}})
                self.answer(200, {"object": "list", "data": [{"id": m, "object": "model"} for m in host.models]})

            def do_POST(self):
                model = json.loads(self.rfile.read(int(self.headers["Content-Length"])))["model"]
                host.asked.append(model)
                if model not in host.models:
                    return self.answer(404, {"error": {"message": f"no model {model}", "type": "NotFoundError"}})
                self.answer(200, {"id": "x", "object": "chat.completion", "model": model, "choices": [
                    {"index": 0, "finish_reason": "stop", "message": {"role": "assistant", "content": "hi"}}]})

            def log_message(self, *args):
                pass

        self.server = http.server.ThreadingHTTPServer(("127.0.0.1", self.port), Handler)
        threading.Thread(target=self.server.serve_forever, daemon=True).start()

    def stop(self):
        self.server.shutdown()
        self.server.server_close()

    def endpoint(self, priority):
        return {"name": self.name, "url": f"http://127.0.0.1:{self.port}", "type": "openai-compatible", "priority": priority,
                "max_active": 4, "model_url": "/v1/models", "health_check_url": "/health", "check_interval": "2s", "check_timeout": "1s"}


def scenario_old_lists(f):
    """A model that a host no longer has after a start is asked of another one, and no client gets its 404."""
    for queue in (QUEUE, {"enabled": False}):
        how = "with the queue" if queue is QUEUE else "without the queue"
        s, b = PlainHost("s", ["x", "y"]), PlainHost("b", ["x"])

        def start():
            f.start_olla([s.endpoint(100), b.endpoint(50)], proxy={"queue": queue}, wait=False)
            wait_for(lambda: f.healthy() >= {"b"}, 10, "b to be found")

        def stop():
            f.close_streams()
            f.proc.send_signal(signal.SIGTERM)
            f.proc.wait(40)

        def ask(model):
            return host_and_status(f.send([user("hello")], model))

        def ask_for(seconds, model):
            ends, got = time.monotonic() + seconds, []
            while time.monotonic() < ends:
                got.append(ask(model))
                f.close_streams()
                time.sleep(0.02)
            return got

        start()
        wait_for(lambda: ask("x") == ("s", 200) and ask("y") == ("s", 200), 10, "the lists")
        stop()
        s.models, s.list_takes = ["y"], 1
        start()
        got = ask_for(2, "x")
        f.check(f"{how}: one whose list is new gets it", set(got) == {("b", 200)}, got)
        stop()

        s.models, b.list_takes = ["x", "y"], 0
        start()
        wait_for(lambda: ask("x") == ("s", 200), 10, "the lists")
        stop()
        s.models, b.list_takes = ["y"], 0.5
        start()
        got = ask_for(2, "x")
        f.check(f"{how}: while all are old it waits for the first new one", set(got) == {("b", 200)}, got)
        f.check(f"{how}: one that only the old list has is asked there", ask("y") == ("s", 200))
        stop()

        s.models = ["x", "y"]
        start()
        wait_for(lambda: ask("x") == ("s", 200), 10, "the lists")
        stop()
        s.stop()
        start()
        time.sleep(3)
        s.models, s.asked = ["y"], []
        s.start()
        got = ask_for(8, "x")
        f.check(f"{how}: one that comes back later without it is not asked", set(got) == {("b", 200)} and "x" not in s.asked, got)
        f.check(f"{how}: and it is used again", ask("y") == ("s", 200))
        stop()
        # Too many bytes for all to wait, then a list that takes longer than any request waits.
        def told_or_b(answer):
            return answer[:2] == (200, "b") or answer[0] == 503 and bool(answer[2])

        def old(s_has, s_takes, b_has, b_takes, lists=True):
            s.models, s.list_takes, b.models, b.list_takes = ["x", "y"], 0, s_has, 0
            start()
            wait_for(lambda: ask("x") == ("s", 200), 10, "the lists")
            stop()
            s.models, s.list_takes, s.lists, b.models, b.list_takes = ["y"], s_takes, lists, b_has, b_takes
            start()

        old(["x"], 4.5, ["x"], 4.5)
        # How many may wait depends on how fast the bodies are read, so only what holds at any speed.
        with ThreadPoolExecutor(16) as pool:
            got = list(pool.map(lambda _: f.send([user("z" * (8 << 20))], "x"), range(16)))
        status = [(r.status, r.headers.get("X-Olla-Endpoint"), r.headers.get("Retry-After")) for r in got]
        f.close_streams()
        f.check(f"{how}: those that may not wait are told to come back", all(told_or_b(g) for g in status), status)
        f.check(f"{how}: and get it once the lists are there", wait_for(lambda: ask("x") == ("b", 200), 15, "b to be known for x") is not None)
        stop()
        old(["y"], 12, ["x"], 1)
        began, got = time.monotonic(), ask("x")
        f.check(f"{how}: it goes to the host that has it since", got == ("b", 200) and time.monotonic() - began < 3, (got, time.monotonic() - began))
        stop()
        old(["x"], 12, ["x"], 12)
        r = f.send([user("hello")], "x")
        f.check(f"{how}: with no new list in time it is told to come back", r.status == 503 and r.headers.get("Retry-After"), r.status)
        f.close_streams()
        stop()
        # One whose list fails is used for what it had, but not while another is still to say.
        old(["y"], 0, ["x"], 4, lists=False)
        ends, got = time.monotonic() + 7, []
        while time.monotonic() < ends:
            r = f.send([user("hello")], "x")
            got.append((r.status, r.headers.get("X-Olla-Endpoint"), r.headers.get("Retry-After")))
            f.close_streams()
            time.sleep(0.02)
        f.check(f"{how}: one whose list fails does not answer for the others", all(told_or_b(g) for g in got) and got[-1][:2] == (200, "b"), sorted(set(got), key=str))
        began = time.monotonic()
        f.check(f"{how}: and is used for what it has, without a wait", ask("y") == ("s", 200) and time.monotonic() - began < 3, time.monotonic() - began)
        stop()
        s.lists = True
        s.stop()
        b.stop()


def scenario_shared_state_folder(f):
    """Another gateway that uses the same folder takes nothing away from what this one remembers."""
    a, off = PlainHost("a", ["m"]), PlainHost("off", ["far"])
    folder = {"history_folder": str(f.dir / "shared")}
    saved = f.dir / "shared" / "hosts-v1.json"

    def status(g, model):
        r = g.send([user("hello")], model)
        g.close_streams()
        return r.status

    def stop(g):
        g.proc.send_signal(signal.SIGTERM)
        g.proc.wait(40)

    f.start_olla([a.endpoint(100), off.endpoint(50)], wait=False, listing="5s", **folder)
    wait_for(lambda: saved.exists() and "far" in saved.read_text(), 25, "the lists to be saved")
    other = f.sibling("other")
    other.start_olla([a.endpoint(100)], wait=False, listing="5s", **folder)
    wait_for(lambda: other.healthy() >= {"a"}, 10, "the other gateway")
    time.sleep(17)  # it looks every 15 s whether there is something to save
    stop(other)
    said = (other.dir / "olla.log").read_text()
    f.check("the other one says once that it does not save", said.count("Another Olla uses the folder of the history") == 1)
    f.check("and has left the file alone", "far" in saved.read_text(), saved.read_text())
    other.start_olla([a.endpoint(100), off.endpoint(50)], wait=False, listing="5s", **folder)
    wait_for(lambda: other.healthy() >= {"a", "off"}, 10, "the other gateway")
    a.models = ["m", "since"]
    stop(f)
    wait_for(lambda: "since" in saved.read_text(), 90, "the other one to save after the first has ended")
    f.check("it saves once the first one has ended", "far" in saved.read_text(), saved.read_text())
    stop(other)
    off.stop()
    f.start_olla([a.endpoint(100), off.endpoint(50)], wait=False, listing="5s", **folder)
    stop(f)
    f.start_olla([a.endpoint(100), off.endpoint(50)], wait=False, listing="5s", **folder)
    wait_for(lambda: f.healthy() >= {"a"}, 10, "the gateway again")
    f.check("the host that is off is still known", status(f, "far") == 503)
    a.stop()


def scenario_dashboard_at_root(f):
    """The address without a path shows the page to those who may see it, and nothing to others."""
    a = Mock(f, "a", ["m"], "m")
    client = "client-key-0123456789"
    clients = [{"name": "alice", "key": client, "keychain": {"a": {"shared": True}}}]
    policy = {"access_policy": {"allowed_cidrs": ["127.0.0.0/8"], "allowed_hosts": ["localhost"]}}
    f.start_olla([endpoint(a, 100, 2, ["m"])], key=client, clients=clients, server={"root_routes": True}, dashboard={"enabled": True, **policy})
    off = f.sibling("off")
    off.start_olla([endpoint(a, 100, 2, ["m"])], key=client, clients=clients, server={"root_routes": True}, dashboard={"enabled": False, **policy},
                   wait=False)  # its status needs a key
    wait_for(lambda: get_json(off.port, "/internal/health")[0], 20, "the one without a dashboard")

    def ask(side, path="/", method="GET", **headers):
        conn = http.client.HTTPConnection("127.0.0.1", side.port, timeout=10)
        conn.request(method, path, None, headers={k.replace("_", "-"): v for k, v in headers.items()})
        resp = conn.getresponse()
        body = resp.read()
        conn.close()
        return resp.status, body, resp.headers.get("Content-Type")

    # A binary built without the page answers 503 for it.
    page = ask(f)
    f.check("the page is at the root", page[0] in (200, 503) and page == ask(f, "/internal/ui/"), page[:1])
    if page[0] == 200:
        files = re.findall(r'(?:src|href)="(/[^"]+)"', page[1].decode())
        got = {p: ask(f, p)[0] for p in files}
        f.check("with its files", len(got) > 1 and set(got.values()) == {200}, got)
    for what, headers in (("a program with a key", bearer(client)), ("one with a wrong key", bearer("wrong")), ("another host name", {"Host": "evil.example"}),
                          ("a visitor of a proxy", {"X_Forwarded_For": "203.0.113.9"}), ("one of a proxy that only tells the protocol", {"X_Forwarded_Proto": "https"}), ("another site's script", {"Origin": "https://evil.example"})):
        got = ask(f, **headers), ask(off, **headers)
        f.check(f"{what} gets what it gets without a dashboard", got[0] == got[1] and got[0][0] in (401, 404), got)
    got = ask(off)[0], ask(f, method="POST")[0], ask(f, "/nothing")[0], ask(f, "/v1/models")[0]
    f.check("nor does anything else change", got == (401, 401, 401, 401), got)
    got = ask(f, "/health")[0], ask(f, "/v1/models", **bearer(client))[0], f.send([user("hi")], "m", path="/v1/chat/completions", headers=bearer(client)).status
    f.check("the routes without a prefix stay", got == (200, 200, 200), got)


def scenario_home(f):
    """A machine whose two cards take the house's requests until a hold sends them to a peer."""
    card_a, card_b = Saguaro(f, "card-a", ["Mid"]), Mock(f, "card-b", ["Tiny"], "Tiny")
    far_1, far_2 = Mock(f, "far-1", ["Tiny"], "Tiny"), Mock(f, "far-2", ["Tiny"], "Tiny")
    hold, there = f.dir / "cards.hold", f.dir / "there.yaml"
    old, dotted = "some-model:7b-instruct-q4_0", "org/model.v1"
    ranking = """
        ranking: [Mid, Tiny]
        tasks:
          house:
            at_least: Tiny
            aliases: ["some-model:7b-instruct-q4_0", org/model.v1, "old-*"]
            prefer_hosts: [%s]
            set: {temperature: 0.2, top_p: 0.9}
            set_for: {Tiny: {top_p: 0.8}}
            force: {chat_template_kwargs: {enable_thinking: false}}
    """
    there.write_text(ranking % "far-2, unknown-here")
    held = {"hold_files": [str(hold)]}
    key = "tester-olla-key-0123456789"
    everything = {n: {"shared": True} for n in ("card-a", "card-b", "peer")}
    pair(f, [saguaro_endpoint(card_a, 100, 0, ["Mid"], **held),
             endpoint(card_b, 90, 2, ["Tiny"], loaded_models_url="", slots_url="/slots", **held)],
         [endpoint(far_1, 100, 4, ["Tiny"]), endpoint(far_2, 90, 4, ["Tiny"])],
         x_side={"model_ranking_file": ranking_file(f, ranking % "card-b"), "server": {"root_routes": True},
                 "proxy": {"queue": QUEUE},
                 "clients": [{"name": "house", "trusted_networks": ["127.0.0.0/8"], "accept_wrong_key": True, "any_model": "house", "keychain": everything},
                             {"name": "tester", "key": key, "leave_free": 1, "keychain": everything}]},
         y_side={"model_ranking_file": str(there), "peer_key": key})
    time.sleep(2.5)
    root, dummy = "/v1/chat/completions", {"Authorization": "Bearer none"}

    def places(headers=None):
        return get_json(f.port, "/olla/places", headers=headers or bearer(key))[1]

    def state(name):
        return next(h for h in places()["hosts"] if h["name"] == name)

    names = {m["id"] for m in get_json(f.port, "/v1/models")[1]["data"]}
    f.check("old names are listed, patterns are not", {"house", old, dotted} <= names and not any("*" in n for n in names), names)
    replies = [f.send([user(f"at home {i}")], m, path=p, headers=h, max_tokens=64)
               for i, (m, p, h) in enumerate([("house", root, None), (old, root, dummy), (dotted, "/v1/messages", None)])]
    got = [(r.endpoint, r.model, r.status) for r in replies]
    f.check("they mean the task, without a key too", got == [("card-b", "Tiny", 200)] * 3, got)
    f.send([user("fields")], old, path=root, temperature=0.7, chat_template_kwargs={"enable_thinking": True, "x": 1})
    seen = card_b.last_request()
    body = seen["body"]
    f.check("the task's fields are added", (body["temperature"], body["top_p"], body["chat_template_kwargs"], body["model"])
            == (0.7, 0.8, {"enable_thinking": False, "x": 1}, "Tiny"), body)
    lost = [("gone/model:1b", root, None), ("old-thing", root, bearer(key)), (None, root, None), ("gone/model:1b", "/v1/messages", None),
            (None, "/v1/messages", None)]
    got = [(r.endpoint, r.model, r.status) for r in [f.send([user("lost")], m, path=p, headers=h, max_tokens=64) for m, p, h in lost]]
    seen = get_json(f.port, "/internal/status/endpoints")[1].get("model_ranking", {}).get("wildcard_names")
    f.check("unknown names and none go to the task", got == [("card-b", "Tiny", 200)] * 5, got)
    f.check("the owner sees which", seen == [{"client": "house", "name": "", "task": "house", "requests": 2},
                                             {"client": "house", "name": "gone/model:1b", "task": "house", "requests": 2},
                                             {"client": "tester", "name": "old-thing", "task": "house", "requests": 1}], seen)
    typo, embed = f.send([user("typo")], "gone/model:1b", path=root, headers=bearer(key)), f.send([], "gone-embedder", path="/v1/embeddings")
    f.check("not another client's, nor embeddings", (typo.status, embed.status) == (404, 404), (typo.status, embed.status))
    forged = [f.send([user("x")], "house", headers=h).status
              for h in ({"X-Forwarded-For": "127.0.0.1"}, {"Via": "1.1 x"}, {"X-Real-IP": "127.0.0.1"}, {"Origin": "http://127.0.0.1"})]
    f.check("a proxied request needs a key", forged == [401] * 4, forged)

    room = places()
    hosts = {h["name"]: (h["places"], h["state"]) for h in room["hosts"]}
    f.check("places are what each host has", hosts == {"card-a": (2, "ready"), "card-b": (2, "ready"), "peer": (8, "ready")}
            and (room["places_total"], room["places_for_you"], room["running"], room["waiting"]) == (12, 11, 0, 0), room)

    chat = Chat(f, "a house chat", old)
    chat.say()
    running = f.send([user("long")], "house", stream=True)
    card_b.set(slots=2, busy=1, settle=False)
    hold.write_text("testing")
    time.sleep(2.8)
    start = time.monotonic()
    r, t = f.send([user("diverted")], old, path=root), chat.say()
    f.check("a hold for both sends all to the peer at once", (r.endpoint, r.status, t.endpoint, time.monotonic() - start < 2)
            == ("peer", 200, "peer", True), (r.endpoint, r.status, t.endpoint, time.monotonic() - start))
    body = f.send([user("fields again")], old, path=root) and far_2.last_request().get("body") or {}
    r = f.send([user("lost again")], "gone/model:1b", path=root)
    f.check("an unknown name goes to the peer too", (r.endpoint, r.status, r.model) == ("peer", 200, "Tiny"), (r.endpoint, r.status, r.model))
    f.check("with the fields, to the host that the peer prefers", (body.get("temperature"), body.get("top_p"), body.get("chat_template_kwargs"))
            == (0.2, 0.8, {"enable_thinking": False}), body)
    f.check("and not to the other", not far_1.last_request().get("body"), far_1.last_request())
    # The peer may have written its last report while the request before this one still ran.
    wait_for(lambda: state("peer")["places"] == 8, 5, "the peer's report")
    own, house, now = state("card-b"), places({"X-None": "1"}), state("card-b")
    f.check("not drained while requests run", (now["state"], now["places"], now["running"], now["drained"]) == ("held", 0, 0, False), now)
    f.check("each client sees its own", (own["running"], house["running"], house["places_total"]) == (0, 1, 8), (own, house))
    f.check("the idle one is drained", state("card-a")["drained"], state("card-a"))
    running.close()
    wait_for(lambda: places({"X-None": "1"})["running"] == 0, 10, "the answer to end")
    time.sleep(2.5)
    f.check("nor while others use it", not state("card-b")["drained"], state("card-b"))
    card_b.set(slots=2, busy=0)
    f.check("then it is", state("card-b")["drained"], state("card-b"))
    hold.unlink()
    time.sleep(2.8)
    r = f.send([user("home again")], old, path=root)
    f.check("without the hold it stays home", (r.endpoint, state("card-b")["drained"]) == ("card-b", False), r.endpoint)
    log = (f.dir / "olla.log").read_text()
    f.check("the open network is warned about", "need NO KEY" in log and log.count("let in for its network") == 1)


def scenario_downgrade(f):
    models = ["Big", "Mid"]
    a = Mock(f, "a", models, "Big")
    f.start_olla([endpoint(a, 100, 4, models)], quality={"downgrade_after": "5s"},
                 proxy={"model_affinity": {"hot_overflow": 2, "swap_protect": "1s"}},
                 model_ranking_file=ranking_file(f, "ranking: [Big, Mid]\ntasks: {best: Big, any: Mid}\n"))

    def ask(model):
        return f.send([user(f"{model} {time.monotonic()}")], model).model

    def loaded():
        return get_json(f.port, "/internal/status/endpoints")[1]["endpoints"][0]["loaded_models"][0]

    got = ask("best")
    needed = time.monotonic()
    f.check("the better model is needed", got == "Big", got)
    got = set()
    while time.monotonic() - needed < 2:  # so that the long one begins well before the 5 s are over
        got.add(ask("any"))
        time.sleep(0.5)
    f.check("so lesser work uses it for now", got == {"Big"}, got)
    stream = f.send([user("long")], "any", stream=True)
    time.sleep(needed + 6 - time.monotonic())
    got = ask("any"), loaded()
    f.check("a running request keeps it", got[0] == "Big" and not got[1]["downgradable"], got)
    stream.close()
    wait_for(lambda: loaded()["downgradable"], 5, "the status to allow it")
    time.sleep(1)
    got = ask("any")
    f.check("lesser work does not count as a need", got == "Mid", got)
    log = (f.dir / "olla.log").read_text()
    f.check("the log says why", "nothing has needed the better model" in log)
    got = ask("best"), ask("any")
    f.check("the better one comes back and stays", got == ("Big", "Big"), got)


def scenario_go_back(f):
    """A host goes back to the default model by itself, once nothing has needed its better one."""
    def has(*names, **extra):
        return {n: {"slots": 2, "context": 131072, "load_ms": 1500, **extra.get(n, {})} for n in names}

    a, empty = Saguaro(f, "a", ["big"]), Saguaro(f, "empty", ["small"])
    a.set(settle=False, capacity=True, installed=has("big", "small"))
    empty.set(settle=False, capacity=True, installed=has("small"), unloaded=True)
    after = 6
    f.start_olla([saguaro_endpoint(a, 100, 0, ["big", "small"]), saguaro_endpoint(empty, 50, 0, ["small"])],
                 proxy={"queue": QUEUE, "model_affinity": {"swap_protect": "10m"}}, quality={"downgrade_after": f"{after}s"}, default_model="any",
                 model_ranking_file=ranking_file(f, "ranking: [big, small]\ntasks: {any: small, best: big}\n"))
    log = lambda: (f.dir / "olla.log").read_text()

    def card(name):
        return next(e for e in get_json(f.port, "/internal/status/endpoints")[1]["endpoints"] if e["name"] == name)

    def loaded(name="a"):
        return [m["model"] for m in card(name).get("loaded_models") or []]

    def ask(model):
        r = f.send([user(f"{model} {time.monotonic()}")], model)
        return r.endpoint, r.status, r.model

    def times(text):
        return log().count(text)

    wait_for(lambda: loaded() == ["big"], 10, "big to be known")
    said = card("a")["loaded_models"][0]
    f.check("the status says when and to what", said.get("goes_back_to") == "small" and said.get("goes_back_at"), said)
    wait_for(lambda: loaded() == ["small"], after + 12, "small to be loaded")
    f.check("nobody has to ask for it", a.stats()["swaps"] == 1 and wait_for(lambda: times("Endpoint has gone back to the default model") == 1, 5, "the log") is not None, a.stats())
    f.check("the log says why", times("for long enough no request has needed the better one") == 1)
    requests = get_json(f.port, "/internal/stats/requests?recent=10")[1]
    f.check("it is in no statistics", not requests.get("recent"), requests.get("recent"))
    f.check("a host with nothing loaded is left alone", loaded("empty") == [] and empty.stats()["requests"] == 0, (loaded("empty"), empty.stats()))

    # A general answer is running when the time has come, and a call by name comes during that.
    got = ask("big")
    f.check("the better one comes when it is named", got == ("a", 200, "big"), got)
    running = f.send([user("a long one")], "any", stream=True)
    f.check("a general chat uses it while it is there", running.endpoint == "a", running.endpoint)
    wait_for(lambda: times("for long enough no request has needed the better one") == 2, after + 12, "its turn")
    time.sleep(3)
    f.check("a running answer goes on to its end", loaded() == ["big"], loaded())
    general = Later(f, [user("general")], model="any", stream=False)
    f.check("what needs no better one does not go there", general.result(10) == ("empty", 200), general.result(0))
    f.check("a call by name does", ask("big") == ("a", 200, "big"))
    f.close_streams()
    time.sleep(after - 3)
    f.check("and ends it", loaded() == ["big"], loaded())
    wait_for(lambda: loaded() == ["small"], after + 12, "small, once that is over too")

    # A load that fails: the host is as after any other failed load, and is left alone for a while.
    f.check("named again", ask("big") == ("a", 200, "big"))
    a.set(settle=False, installed=has("big", "small", small={"fails": True}))
    # Twice now the better one was wanted again at once, so it is kept for four times as long.
    wait_for(lambda: times("could not go back to the default model") == 1, 4 * after + 15, "the load to fail")
    f.check("it was kept for longer, as it has come back at once twice", f'"after":"{4 * after}s"' in log())
    a.set(settle=False, status="ok")
    wait_for(lambda: not card("a").get("paused"), 10, "the host to take requests again")
    got = ask("big")
    f.check("after a failed load the next request gets its model", got == ("a", 200, "big"), got)
    time.sleep(after + 4)
    f.check("and it is not tried again at once", times("for long enough no request has needed the better one") <= 4 and times("could not go back") == 1)


def scenario_go_back_needs(f):
    """What the default model cannot do on a host counts as need of the better one, whatever the reason."""
    usual, far = 131072, 1048576
    picture = [{"role": "user", "content": [{"type": "text", "text": "what"}, {"type": "image_url", "image_url": {"url": "data:image/png;base64,iVBORw0KGgo="}}]}]
    tool = [{"type": "function", "function": {"name": "look", "parameters": {"type": "object"}}}]
    kinds = {  # what small and big are like there, what is asked for, and how a linked gateway would say it
        "general": ({}, {}, "any", {}),
        "pictures": ({"no_images": True}, {}, "any", {"messages": picture}),
        "tools": ({"extra": {"abilities": {"images": True, "tools": False}}}, {}, "any", {"tools": tool}),
        "task": ({}, {"context": far}, "long", {}),
        "ending": ({}, {"context": far}, "any-512", {}),
        "length": ({"context": 8192}, {}, "any", {"messages": [user("word " * 12000)]}),
    }
    hosts, period = {}, 6
    for kind, (small, big, _, _) in kinds.items():
        hosts[kind] = Saguaro(f, kind, ["big"])
        base = {"slots": 2, "context": usual, "load_ms": 500}
        hosts[kind].set(settle=False, capacity=True, installed={"big": {**base, **big}, "small": {**base, **small}})
    key = {kind: f"key-of-{kind}-0123456789" for kind in [*kinds, "all"]}
    f.start_olla([saguaro_endpoint(h, 100, 0, ["big", "small"]) for h in hosts.values()], key=key["all"],
                 proxy={"queue": QUEUE, "context_fit": {"enabled": True}}, quality={"downgrade_after": f"{period}s"}, default_model="any",
                 model_ranking_file=ranking_file(f, "ranking: [big, small]\ntasks: {any: small, long: {at_least: small, context: 300000}}\n"),
                 clients=[{"name": kind, "key": key[kind], "keychain": {kind: {"shared": True}}} for kind in kinds] + [{"name": "all", "key": key["all"], "hosts": "all"}])

    def work(kind, linked, got):
        _, _, model, body = kinds[kind]
        headers = bearer(key[kind])
        if linked:
            headers |= {"Via": "1.1 olla/v1", "X-Olla-Task": model, "X-Olla-Min-Context": {"task": "300000", "ending": "524288"}.get(kind, "0")}
        end = time.monotonic() + 3 * period
        while time.monotonic() < end:
            r = f.send(body.get("messages") or [user("hi")], "big" if linked else model, headers=headers, **({"tools": body["tools"]} if "tools" in body else {}))
            got.append((r.status, r.model))
            time.sleep(1)

    for linked in (False, True):
        answers = {kind: [] for kind in kinds if not (linked and kind == "general")}
        threads = [threading.Thread(target=work, args=(kind, linked, got)) for kind, got in answers.items()]
        [t.start() for t in threads]
        [t.join() for t in threads]
        for kind, got in answers.items():
            swaps, want = hosts[kind].stats()["swaps"], int(kind == "general")
            f.check(f"{kind}{' through a link' if linked else ''}: {want} loads in three periods", swaps == want and {s for s, _ in got} == {200},
                    (swaps, [(k, len(list(g))) for k, g in itertools.groupby(got)]))
    wait_for(lambda: all(h.stats()["swaps"] == 1 for h in hosts.values()), 3 * period + 10, "all to go back once nobody asks")
    f.check("and then each goes back once", True)


def scenario_go_back_others(f):
    """What others do with a host's model keeps it there, as far as the host tells of it."""
    period, listed, idle = 6, {"request_state": "real", "idle_s": -1}, {"idle_s": -1}
    kinds = {  # what the host says, who asks, and how many loads that makes while they do
        "others-list": (listed, "others", 0), "others-idle": (idle, "others", 0),
        "ours-list": (listed, "ours", 1), "ours-idle": (idle, "ours", 1), "both": (listed, "both", 0),
    }
    hosts = {kind: Saguaro(f, kind, ["big"]) for kind in kinds}
    for kind, (says, _, _) in kinds.items():
        hosts[kind].set(settle=False, capacity=True, installed={n: {"slots": 4, "context": 131072, "load_ms": 1500} for n in ("big", "small")}, **says)
    key = {kind: f"key-of-{kind}-0123456789" for kind in [*kinds, "all"]}
    f.start_olla([saguaro_endpoint(h, 100, 0, ["big", "small"]) for h in hosts.values()], key=key["all"],
                 proxy={"queue": QUEUE}, quality={"downgrade_after": f"{period}s"}, default_model="any",
                 model_ranking_file=ranking_file(f, "ranking: [big, small]\ntasks: {any: small}\n"),
                 clients=[{"name": kind, "key": key[kind], "keychain": {kind: {"shared": True}}} for kind in kinds] + [{"name": "all", "key": key["all"], "hosts": "all"}])
    got = {kind: [] for kind in kinds}

    def directly(kind):
        conn = http.client.HTTPConnection("127.0.0.1", hosts[kind].port, timeout=30)
        conn.request("POST", "/v1/chat/completions", json.dumps({"model": "big", "messages": [user("x")], "stream": False}), {"Content-Type": "application/json"})
        answer = conn.getresponse()
        answer.read()
        got[kind].append(answer.status)

    def work(kind, who):
        end = time.monotonic() + 3 * period
        while time.monotonic() < end:
            if who != "ours":
                directly(kind)
            if who != "others":
                got[kind].append(f.send([user("hi")], "any", headers=bearer(key[kind])).status)
            time.sleep(1)

    threads = [threading.Thread(target=work, args=(kind, who)) for kind, (_, who, _) in kinds.items()]
    [t.start() for t in threads]
    [t.join() for t in threads]
    for kind, (_, _, want) in kinds.items():
        f.check(f"{kind}: {want} loads in three periods", hosts[kind].stats()["swaps"] == want and set(got[kind]) == {200}, (hosts[kind].stats()["swaps"], got[kind]))
    wait_for(lambda: all(h.stats()["swaps"] == 1 for h in hosts.values()), 3 * period + 10, "all to go back once nobody asks")
    f.check("and then each goes back once", True)


def scenario_go_back_unseen(f):
    """Others take a host back at once and it says nothing about them: that is one try, which does not go on."""
    a = Saguaro(f, "a", ["big"])
    a.set(settle=False, capacity=True, installed={n: {"slots": 2, "context": 131072, "load_ms": 1000} for n in ("big", "small")})
    f.start_olla([saguaro_endpoint(a, 100, 0, ["big", "small"])], proxy={"queue": {**QUEUE, "max_wait": "4s"}}, quality={"downgrade_after": "5s"}, default_model="any",
                 model_ranking_file=ranking_file(f, "ranking: [big, small]\ntasks: {any: small}\n"))
    log = lambda: (f.dir / "olla.log").read_text()
    end = time.monotonic() + 30
    while time.monotonic() < end:
        with contextlib.suppress(OSError):
            conn = http.client.HTTPConnection("127.0.0.1", a.port, timeout=30)
            conn.request("POST", "/v1/chat/completions", json.dumps({"model": "big", "messages": [user("x")], "stream": False}), {"Content-Type": "application/json"})
            conn.getresponse().read()
        time.sleep(0.5)
    f.check("its turn comes once, not each time the host is free", log().count("for long enough no request has needed the better one") == 1)
    f.check("that costs the load of the other and the one back", a.stats()["swaps"] == 2, a.stats())
    f.check("the log says that it has given up, and waits longer", len(re.findall("somebody has had it loaded again at once|could not go back to the default model", log())) == 1 and log().count("How long an endpoint keeps a better model") == 1)


def scenario_go_back_chat(f):
    """A chat that the default model cannot go on with has the better one loaded, and is not kept waiting by its own turns. By those of others it is, and that can be seen."""
    waits = {"queue": {"enabled": True}, "context_fit": {"enabled": True}}  # as by default
    a = Saguaro(f, "a", ["big"])
    a.set(settle=False, capacity=True, installed={"big": {"slots": 2, "context": 131072, "load_ms": 1000}, "small": {"slots": 2, "context": 8192, "load_ms": 1000, "no_images": True}})
    # Nothing but the times of the timer differs from the defaults.
    f.start_olla([saguaro_endpoint(a, 100, 0, ["big", "small"])], proxy=waits, quality={"downgrade_after": "6s"}, default_model="any",
                 model_ranking_file=ranking_file(f, "ranking: [big, small]\ntasks: {any: small}\n"))
    log = lambda: (f.dir / "olla.log").read_text()
    picture = [{"type": "text", "text": "what is this"}, {"type": "image_url", "image_url": {"url": "data:image/png;base64,AAAA"}}]
    chats = {}

    def say(name, content, timeout=30):
        chat = chats.setdefault(name, [])
        chat.append(user(content))
        began = time.monotonic()
        r = f.send(list(chat), "any", timeout=timeout)
        chat.append({"role": "assistant", "content": "ok"})
        return r.status, r.model, time.monotonic() - began

    for n, (name, more) in enumerate({"picture": picture, "length": "word " * 9000}.items()):
        wait_for(lambda: log().count("Endpoint has gone back to the default model") == n + 1, 40, "small to be loaded")
        got = [say(name, text) for text in (f"begin with {name}", "go on")]
        f.check("the default model answers", [r[:2] for r in got] == [(200, "small")] * 2, got)
        got = say(name, more)
        f.check("the chat goes on with the better one at once: " + name, got[:2] == (200, "big") and got[2] < 15, got)

    wait_for(lambda: log().count("Endpoint has gone back to the default model") == 3, 60, "small to be loaded again")
    say("other", "somebody else")
    say("mine", "begin")
    chats["mine"].append(user(picture))
    waiting = Later(f, list(chats["mine"]), model="any")
    wait_for(lambda: "Request waits for recent chats with another model" in log(), 6, "the request to wait")
    live = get_json(f.port, "/internal/stats/requests")[1]["live"]
    f.check("another chat protects its model, and the request says so", live[0]["state"] == "waiting" and {k: live[0].get("waits_for", {}).get(k) for k in ("host", "model")} == {"host": "a", "model": "small"}, live)
    f.check("the log says so once", log().count("Request waits for recent chats with another model") == 1)


def scenario_go_back_held(f):
    """A host that is held while it goes back does not keep the others from theirs."""
    waits = {"queue": {"enabled": True}}  # as by default
    hosts = {n: Saguaro(f, n, ["big"]) for n in "ab"}
    for host in hosts.values():
        host.set(settle=False, capacity=True, installed={n: {"slots": 2, "context": 131072, "load_ms": 4000} for n in ("big", "small")})
    holds = {n: f.dir / f"{n}.hold" for n in hosts}
    f.start_olla([saguaro_endpoint(hosts[n], 100, 0, ["big", "small"], hold_files=[str(holds[n])]) for n in hosts], proxy=waits, quality={"downgrade_after": "6s"},
                 default_model="any", model_ranking_file=ranking_file(f, "ranking: [big, small]\ntasks: {any: small}\n"))
    log = lambda: (f.dir / "olla.log").read_text()
    wait_for(lambda: '"reason":"loading"' in log() or '"reason":"switching"' in log(), 30, "a load")
    first = re.search(r'"endpoint":"([ab])"[^\n]*"reason":"(?:loading|switching)"', log()).group(1)
    other = "b" if first == "a" else "a"
    f.check("one host loads at a time", hosts[other].stats()["swaps"] == 0)
    holds[first].touch()
    wait_for(lambda: log().count("Endpoint has gone back to the default model") == 1, 20, "the other to have its turn")
    f.check("the other has its turn while the first is held", hosts[other].stats()["swaps"] == 1, hosts[other].stats())
    f.check("the hold is no failure", "could not go back to the default model" not in log() and log().count("Endpoint is held, so its turn to load a model has to come again") == 1)


def scenario_go_back_restart(f):
    """An instance that is only tried beside the live one never has a host go back. A stop during the load is quick, and the next start goes on from there."""
    a = Saguaro(f, "a", ["big"])
    a.set(settle=False, capacity=True, installed={n: {"slots": 2, "context": 131072, "load_ms": 3000} for n in ("big", "small")})
    f.start_olla([saguaro_endpoint(a, 100, 0, ["big", "small"])], proxy={"queue": {"enabled": True}}, quality={"downgrade_after": "5s"}, default_model="any",
                 model_ranking_file=ranking_file(f, "ranking: [big, small]\ntasks: {any: small}\n"), wait=False)
    f.proc.kill()  # only for its config
    f.proc.wait()
    config = str(f.dir / "olla.yaml")
    tried = f.spawn([f.olla_bin, "-c", config], "tried", env={"OLLA_TRIAL": "true"})
    wait_for(lambda: f.healthy() == {"a"}, 20, "the host to be healthy")
    time.sleep(12)
    r = f.send([user("hi")], "any")
    f.check("a trial leaves the host as it is, and uses what is there", (r.status, r.model, a.stats()["swaps"]) == (200, "big", 0), (r.status, r.model, a.stats()))
    tried.terminate()
    tried.wait(10)

    live = f.spawn([f.olla_bin, "-c", config], "live")
    wait_for(lambda: a.stats()["swaps"] == 1, 30, "small to be loaded")
    began = time.monotonic()
    live.terminate()
    live.wait(15)
    took = time.monotonic() - began
    f.check("a stop during the load does not wait for it", took < 4, took)
    f.check("and is no fault in the log", '"level":"ERROR"' not in (f.dir / "live.log").read_text())
    f.spawn([f.olla_bin, "-c", config], "next")
    wait_for(lambda: f.healthy() == {"a"}, 30, "the host to be healthy again")
    r = f.send([user("hi")], "any")
    time.sleep(10)
    f.check("the next start uses what was loaded", (r.status, r.model, a.stats()["swaps"]) == (200, "small", 1), (r.status, r.model, a.stats()))


def scenario_trial_default(f):
    """A trial of settings with another default model does not make the live one load its own."""
    a = Saguaro(f, "a", ["small"], tps=100)
    a.set(settle=False, capacity=True, installed={n: {"slots": 2, "context": 131072, "load_ms": 300} for n in ("big", "small")})
    f.start_olla([saguaro_endpoint(a, 100, 0, ["big", "small"])], default_model="big")
    live, live_port = json.loads((f.dir / "olla.yaml").read_text()), f.port
    left = "an unknown name: the live one was not asked, it means big there"

    def staged(name, **change):
        """The output of a trial with settings that differ by change."""
        config = {**live, **change}
        config["server"] = {**live["server"], "port": free_port()}
        path, address = f.dir / f"{name}.yaml", f"http://127.0.0.1:{config['server']['port']}"
        path.write_text(json.dumps(config))
        tried = f.spawn([f.olla_bin, "-c", str(path)], name, env={"OLLA_TRIAL": "true"})
        wait_for(lambda: get_json(config["server"]["port"], "/internal/health")[0] == 200, 20, f"{name} to be up")
        out = subprocess.run([f.olla_bin, "-c", str(path), "--trial", "all", address, f"http://127.0.0.1:{live_port}"],
                             capture_output=True, text=True, timeout=120, check=False).stdout
        tried.terminate()
        tried.wait(10)
        return out

    out = staged("another", default_model="small")
    f.check("the live one is not asked, and the output says so", left in out, out)
    f.check("no host has loaded anything", a.stats()["swaps"] == 0, a.stats())
    f.check("the live one still answers with what is loaded", f.send([user("hi")], "small").model == "small")
    f.send([user("hi")], "big")
    wait_for(lambda: a.stats()["swaps"] == 1, 10, "big to be loaded")
    time.sleep(2.5)
    out = staged("loaded")
    f.check("with its default loaded they are compared", "ok    an unknown name: 200 as live" in out, out)


def scenario_go_back_taken(f):
    """Others take the host back during its load, while requests wait here that either model would do for."""
    waits = {"queue": {"enabled": True}, "context_fit": {"enabled": True}}  # as by default
    a = Saguaro(f, "a", ["big"])
    a.set(settle=False, capacity=True, installed={n: {"slots": 2, "context": 131072, "load_ms": 2000} for n in ("big", "small")})
    f.start_olla([saguaro_endpoint(a, 100, 0, ["big", "small"])], proxy=waits, quality={"downgrade_after": "6s"}, default_model="any",
                 model_ranking_file=ranking_file(f, "ranking: [big, small]\ntasks: {any: small}\n"))
    end, slowest = time.monotonic() + 40, 0

    def others():
        while time.monotonic() < end:
            with contextlib.suppress(OSError, http.client.HTTPException):
                conn = http.client.HTTPConnection("127.0.0.1", a.port, timeout=30)
                conn.request("POST", "/v1/chat/completions", json.dumps({"model": "big", "messages": [user("x")], "stream": False}), {"Content-Type": "application/json"})
                conn.getresponse().read()
            time.sleep(0.5)

    thread = threading.Thread(target=others)
    thread.start()
    answers = []
    while time.monotonic() < end:
        began = time.monotonic()
        r = f.send([user(f"hi {began}")], "any", timeout=60)
        answers.append(r.status)
        slowest = max(slowest, time.monotonic() - began)
        time.sleep(1)
    thread.join()
    f.check("every request is answered", set(answers) == {200}, answers)
    # One that still waited for the other model would have it loaded again and again for 30 s.
    f.check("nobody goes on loading the one that was given up", 2 <= a.stats()["swaps"] <= 4, a.stats())
    f.check("and nobody waits for it", slowest < 15, slowest)


def scenario_named_later(f):
    """A model that is named while a better one is busy is loaded once its host is free, without another request."""
    a = Saguaro(f, "a", ["big"])
    a.set(settle=False, capacity=True, installed={n: {"slots": 2, "context": 131072, "load_ms": 1000} for n in ("big", "small")}, request_state="real")
    f.start_olla([saguaro_endpoint(a, 100, 0, ["big", "small"])], proxy={"queue": QUEUE, "model_affinity": {"swap_protect": "2s"}},
                 quality={"downgrade_after": "20s"}, model_ranking_file=ranking_file(f, "ranking: [big, small]\ntasks: {any: small}\n"))
    log = lambda: (f.dir / "olla.log").read_text()
    f.send([user("a long one")], "big", stream=True)
    r = f.send([user("hi")], "small")
    f.check("the better one answers while it is busy", (r.status, r.model) == (200, "big"), (r.status, r.model))
    time.sleep(8)
    f.check("it is left alone as long as that runs", a.stats()["swaps"] == 0, a.stats())
    f.close_streams()
    wait_for(lambda: a.stats()["swaps"] == 1, 15, "small to be loaded")
    wait_for(lambda: log().count("Endpoint is free and will load a model that was asked for by its name") == 1, 5, "the log")
    r = f.send([user("hi again")], "small")
    f.check("nobody had to ask for it again", (r.status, r.model, a.stats()["swaps"]) == (200, "small", 1), (r.status, r.model, a.stats()))
    f.check("and big is loaded when it is named", f.send([user("x")], "big").model == "big")
    time.sleep(8)
    f.check("it is loaded once and not each time", a.stats()["swaps"] == 2, a.stats())
    f.check("the program's own request is in no statistics", len(get_json(f.port, "/internal/stats/requests?recent=10")[1]["recent"]) == 4)


def scenario_live_keys(f):
    a = Mock(f, "a", ["m"], "m")
    alice, bob, on_a = "alice-old-key-0123456789", "bob-old-key-0123456789", "token-on-a-0123456789"
    bob_file = f.dir / "bob.key"
    bob_file.write_text(bob)
    f.start_olla([endpoint(a, 100, 4, ["m"], auth={"type": "bearer", "token": on_a})], key=alice, clients=[
        {"name": "alice", "key": alice, "max_concurrent": 1, "keychain": {"a": {"shared": True}}},
        {"name": "bob", "key_file": str(bob_file), "keychain": {"a": {"key": "bob-on-a-0123456789"}}}])
    pid = f.proc.pid

    def status(key):
        return f.send([user(f"hello {time.monotonic()}")], headers=bearer(key), timeout=10).status

    def takes(label, key, seconds=8):
        try:
            wait_for(lambda: status(key) == 200, seconds, label)
            f.check(label, True)
        except Exception as e:
            f.check(label, False, e)

    out = subprocess.run([f.olla_bin, "--new-key"], cwd=REPO, capture_output=True, text=True, check=True).stdout
    made = dict(line.split(":", 1) for line in out.splitlines())
    key, key_hash = made["key"].strip(), made["key_hash"].strip()
    running = f.send([user("a long one")], headers=bearer(alice), stream=True)

    def hashed(c):
        del c["clients"][0]["key"]
        c["clients"][0]["key_hash"] = key_hash
        c["clients"][0]["max_concurrent"] = 2

    f.change(hashed)
    takes("a new key works without a restart", key)
    f.check("the old one does not", status(alice) == 401)
    f.check("the hash is no key", status(key_hash) == 401)
    got = queue_stats(f, key)["clients"][0]
    f.check("the running answer still counts for the client", (got["running"], got["max_concurrent"]) == (1, 2), got)
    try:
        f.check("and goes on to its end", b"[DONE]" in running.drain())
    except Exception as e:
        f.check("and goes on to its end", False, e)

    bob_file.write_text("bob-new-key-0123456789")
    takes("a changed key file is enough", "bob-new-key-0123456789")
    f.check("its old key is refused", status(bob) == 401)

    # A file that is written slowly is never read half way.
    path = f.dir / "olla.yaml"
    config = json.loads(path.read_text())
    config["clients"].append({"name": "carl", "key": "carl-key-0123456789", "keychain": {"a": {"shared": True}}})
    config["server"]["read_timeout"] = "99s"
    text = json.dumps(config, indent=2)
    with open(path, "w") as out:
        for i in range(0, len(text), len(text) // 6):
            out.write(text[i:i + len(text) // 6])
            out.flush()
            time.sleep(0.9)
    takes("a slowly written file counts once it is whole", "carl-key-0123456789")
    got = f.config_status()
    f.check("what needs a restart is named", got.get("needs_restart") == ["server.read_timeout"], got)
    log = (f.dir / "olla.log").read_text()
    f.check("and no error came of it", "Config file cannot be used" not in log)

    path.write_text(text[:len(text) // 2])
    wait_for(lambda: f.config_status().get("error"), 8, "the fault to show")
    f.check("with half a file everybody keeps working", (status(key), status("carl-key-0123456789")) == (200, 200))
    path.write_text(text.replace('"carl"', '"alice"'))
    f.proc.send_signal(signal.SIGHUP)
    wait_for(lambda: "twice" in f.config_status().get("error", ""), 1.5, "SIGHUP to be quick")
    f.check("a fault in one client changes nothing for the others", (status(key), status("carl-key-0123456789")) == (200, 200))
    path.write_text(text)
    f.proc.send_signal(signal.SIGHUP)
    wait_for(lambda: not f.config_status().get("error"), 1.5, "SIGHUP to be quick")
    f.change(lambda c: c["clients"].pop())
    wait_for(lambda: status("carl-key-0123456789") == 401, 8, "carl to be gone")
    f.check("a removed client is refused, the others are not", status(key) == 200)
    f.check("it was one process all the time", f.proc.poll() is None and f.proc.pid == pid)
    log = (f.dir / "olla.log").read_text()
    secrets = [alice, bob, on_a, key, key_hash, key_hash[7:], "bob-new-key-0123456789", "bob-on-a-0123456789", "carl-key-0123456789"]
    f.check("no key, token or hash is in the log", not [s for s in secrets if s in log], [s for s in secrets if s in log])


def scenario_peers_all_hosts(f):
    """Two linked Ollas whose clients need no list of hosts, the one for the other side included."""
    a, b = Mock(f, "a", ["m", "x-only"], "m"), Mock(f, "b", ["new"], "new")
    c = Mock(f, "c", ["m", "y-only"], "m")
    home, away, back, few = "alice-at-x-0123456789", "x-at-y-0123456789", "y-at-x-0123456789", "few-at-x-0123456789"
    hold_a, hold_c = f.dir / "a.hold", f.dir / "c.hold"
    y = pair(f, [endpoint(a, 100, 1, ["m"], hold_files=[str(hold_a)])], [endpoint(c, 100, 4, ["m"], hold_files=[str(hold_c)])],
             x_side={"peer_key": away, "clients": [{"name": "alice", "key": home}, {"name": "y", "key": back, "hosts": "all"},
                                                   {"name": "few", "key": few, "keychain": {"a": {"shared": True}}}]},
             y_side={"peer_key": back, "clients": [{"name": "x", "key": away}]})
    alice, visitor = bearer(home), {**bearer(away), "X-Proxied-By": "Olla/1.0"}
    wait_for(lambda: "y-only" in listed(f, home), 20, "models listed")
    time.sleep(2.2)
    held = f.send([user("fills a")], headers=alice, stream=True)
    r = f.send([user("second")], headers=alice)
    f.check("a linked gateway is used without being listed", (held.endpoint, r.status, r.endpoint) == ("a", 200, "peer"), (held.endpoint, r.status, r.endpoint))
    f.check("a client with a list gets no more than that", "y-only" not in listed(f, few) and f.send([user("few")], "y-only", headers=bearer(few)).status == 404)
    held.close()
    r = f.send([user("abroad")], "y-only", headers=alice)
    f.check("also for a model that only it has", (r.status, r.endpoint) == (200, "peer"), (r.status, r.endpoint))

    report = fleet_report(y, away)[1]
    f.check("the other side sees only the hosts here", "y-only" in report and "x-only" not in report, set(report))
    names = lambda headers: [h["name"] for h in get_json(y.port, "/olla/places", headers=headers)[1]["hosts"]]
    f.check("also in the places", names(visitor) == ["c"], names(visitor))
    models = lambda headers: {m["id"] for m in get_json(y.port, "/olla/proxy/v1/models", headers=headers)[1]["data"]}
    f.check("and in the list of models", "y-only" in models(visitor) and "x-only" not in models(visitor), models(visitor))
    f.check("the key alone, without the other Olla, reaches the link", "x-only" in models(bearer(away)), models(bearer(away)))
    r = y.send([user("bounce")], "x-only", headers=visitor)
    f.check("what came through an Olla is not sent back", r.status in (404, 503) and ran_on([a, c], "bounce") is None, (r.status, r.endpoint))
    hold_a.touch()
    hold_c.touch()
    wait_for(lambda: fleet_report(y, away)[0] == 503 and fleet_report(f, back)[0] == 503, 10, "both sides to be held")
    r = f.send([user("circle")], headers=alice)
    f.check("with all hosts held it does not go in circles", r.status == 503 and ran_on([a, c], "circle") is None, (r.status, r.endpoint))
    hold_a.unlink()
    hold_c.unlink()

    def edit(config):
        config["discovery"]["static"]["endpoints"].append({k: v for k, v in endpoint(b, 90, 4, ["new"]).items() if k != "_models"})
    f.change(edit)
    wait_for(lambda: f.send([user("anybody?")], "new", headers=alice).endpoint == "b", 15, "the new host to be used")
    f.check("a host that is added needs no change of a client", True)
    f.check("except of one with a list", f.send([user("few")], "new", headers=bearer(few)).status == 404)


def scenario_live_hosts(f):
    a, b, s = Mock(f, "a", ["m"], "m"), Mock(f, "b", ["m"], "m"), Saguaro(f, "s", ["m"])
    f.start_olla([])
    r = f.send([user("anybody?")])
    f.check("it runs without any host", r.status >= 400, r.status)

    def hosts():
        return {e["name"]: e for e in get_json(f.port, "/internal/status/endpoints")[1]["endpoints"]}

    def use(*endpoints):
        def edit(c):
            c["discovery"]["static"]["endpoints"] = list(endpoints)
        f.change(edit)

    def on(name, what):
        wait_for(lambda: f.send([user(f"where {time.monotonic()}")], timeout=10).endpoint == name, 12, what)

    on_a, on_b = endpoint(a, 100, 4, ["m"]), endpoint(b, 90, 4, ["m"])
    use(on_a, on_b)
    on("a", "added hosts to be used")
    f.check("added hosts are used", True)
    chat = Chat(f, "stay with me")
    first = chat.say().endpoint
    stream = f.send([user("a long one")], stream=True)
    f.check("both are on a", (first, stream.endpoint) == ("a", "a"), (first, stream.endpoint))

    swaps = total_swaps(a, b)
    hold = f.dir / "a.hold"
    use({**on_a, "priority": 80, "max_active": 3, "hold_files": [str(hold)]}, on_b)
    on("b", "the changed priority")
    got = hosts()["a"]
    f.check("a changed host stays up with its model", got["status"] == "healthy" and got["loaded_models"][0]["model"] == "m", got)
    r = chat.say()
    f.check("its chat stays", (r.endpoint, r.status) == ("a", 200), r.endpoint)
    hold.write_text("since=now")
    wait_for(lambda: hosts()["a"].get("paused"), 8, "the new hold file")
    r = chat.say()
    f.check("a hold file that was added holds it", r.endpoint == "b", r.endpoint)
    hold.unlink()

    use(on_b, saguaro_endpoint(s, 95, 2, ["m"]))
    on("s", "the Saguaro to take over")
    wait_for(lambda: hosts()["s"].get("host", {}).get("version") or hosts()["s"].get("loaded_models"), 8, "its report")
    f.check("a removed host is gone from the status", set(hosts()) == {"b", "s"}, set(hosts()))
    f.check("nothing was loaded for all this", total_swaps(a, b) == swaps, (swaps, total_swaps(a, b)))
    asked = a.last_request()
    try:
        whole = stream.drain()
        f.check("an answer from the removed host goes on to its end", b"[DONE]" in whole, whole)
    except Exception as e:
        f.check("an answer from the removed host goes on to its end", False, e)
    f.check("it gets nothing new", a.last_request() == asked, a.last_request())
    use()
    wait_for(lambda: hosts() == {}, 8, "no hosts")
    r = f.send([user("and now?")])
    f.check("the last host can go too", r.status >= 400, r.status)
    use(on_a)
    on("a", "a to be back")
    f.check("and come back", True)


def history(f, query="by=task,host", headers=None):
    return get_json(f.port, f"/internal/stats/history?{query}", headers=headers)


def scenario_history(f):
    """The hourly summaries outlive a restart and a kill, and nothing that is wrong with their
    folder is in the way of a request."""
    a = Mock(f, "a", ["m"], "m", tps=1000)
    folder = f.dir / "olla-history"
    f.start_olla([endpoint(a, 100, 8, ["m"])])

    # An answer is kept for half a minute, so each look asks in another order.
    orders = itertools.permutations(["task", "client", "rank", "host", "model"])

    def count():
        return sum(g["count"] for g in history(f, "by=" + ",".join(next(orders)))[1]["groups"])

    def again(name, **kw):
        f.proc = f.spawn([f.olla_bin, "-c", str(f.dir / "olla.yaml")], name, **kw)
        wait_for(lambda: f.healthy() >= {"a"}, 20, f"{name} to be up")

    def stop(how=signal.SIGTERM):
        f.proc.send_signal(how)
        f.proc.wait(20)

    def warnings(name):
        lines = [line for line in (f.dir / f"{name}.log").read_text().splitlines() if '"WARN"' in line and "history" in line.lower()]
        return lines

    def files():
        return sorted(folder.glob("history-v2-*.jsonl"))

    for i in range(3):
        f.send([user(f"my secret plan {i}")], headers={"X-Session-Id": "secret-session"})
    f.send([user("nobody has it")], "made-up-model")
    got = history(f)[1]
    f.check("it is on without a setting", wait_for(lambda: count() == 4, 15, "the summaries") < 15 and got["on_disk"], got)
    stop()
    text = "".join(p.read_text() for p in files())
    f.check("the last hour is written at the end", len(files()) >= 1 and '"m"' in text, files())
    f.check("without text, chats, addresses and unknown models", not [s for s in ("secret", "127.0.0.1", "made-up") if s in text], text[:500])

    again("after-stop")
    f.check("a restart keeps it", wait_for(lambda: count() == 4, 10, "the old numbers") < 10)
    f.send([user("lost")])
    wait_for(lambda: count() == 5, 15, "one more")
    stop(signal.SIGKILL)
    with open(files()[-1], "a") as out:
        out.write('{"hour":"20')  # as a file system that lost the end would leave it
    again("after-kill")
    f.check("a kill loses only the last minutes, and half a line nothing", wait_for(lambda: count() == 4, 10, "the old numbers") < 10, count())
    f.check("and the log says so once", len(warnings("after-kill")) == 1, warnings("after-kill"))

    other = f.sibling("other")
    other.start_olla([endpoint(a, 100, 8, ["m"])], history_folder=str(folder), clients=[{"name": "alice", "key": "alice-key-0123456789"}],
                     key="alice-key-0123456789", dashboard={"enabled": True})
    other.send([user("another gateway")], headers=bearer("alice-key-0123456789"))
    time.sleep(1)
    got = history(other)[1]
    f.check("two gateways never share a folder", not got["on_disk"] and "another" in got.get("problem", "") and sum(g["count"] for g in got["groups"]) == 1, got)
    got = history(other, headers=bearer("alice-key-0123456789"))
    f.check("a client's key does not open it", got[0] == 403 and "groups" not in str(got[1]), got)
    stop()

    before = files()[-1].read_bytes()
    folder.chmod(0o500)
    try:
        again("read-only")
        r = f.send([user("read-only")])
        f.check("requests go on with a folder that is read-only", r.status == 200 and wait_for(lambda: count() >= 1, 15, "the numbers in memory") < 15, r.status)
        stop()
        f.check("with one warning, and what was there stays", f.proc.returncode == 0 and len(warnings("read-only")) == 1 and files()[-1].read_bytes() == before,
                (f.proc.returncode, warnings("read-only")))
    finally:
        folder.chmod(0o700)

    state = f.dir / "state"
    state.mkdir()
    again("state", env={"STATE_DIRECTORY": str(state)})
    f.send([user("for systemd")])
    wait_for(lambda: count() == 1, 15, "the numbers")
    stop()
    f.check("the folder that systemd gives is used", bool(list(state.glob("olla-history/history-v2-*.jsonl"))), list(state.rglob("*")))


def scenario_history_questions(f):
    """Many questions about all days, from programs that have gone: they end, and hold up neither
    other questions, nor what is written, nor a stop."""
    a = Mock(f, "a", ["m"], "m", tps=1000)
    folder = f.dir / "olla-history"
    folder.mkdir()
    today = datetime.datetime.now(datetime.timezone.utc).replace(hour=0, minute=0, second=0, microsecond=0)
    times = {"b": [n for i in range(40, 80) for n in (i, 2)], "s": 99.5}
    for back in range(1, 89):
        day = today - datetime.timedelta(days=back)
        with open(folder / f"history-v1-{day:%Y-%m-%d}.jsonl", "w") as out:
            for hour in range(24):
                for i in range(15):
                    entry = {"hour": f"{day + datetime.timedelta(hours=hour):%Y-%m-%dT%H:%M:%SZ}", "task": f"t{i % 3}", "client": f"c{i % 5}", "host": f"h{i}",
                             "model": f"m{back % 20}", "rank": 5, "ends": {"answer": 80}, "turn": times, "line": times, "queue": times, "read": times, "write": times}
                    out.write(json.dumps(entry, separators=(",", ":")) + "\n")
    f.start_olla([endpoint(a, 100, 8, ["m"])])
    size = sum(p.stat().st_size for p in folder.iterdir())
    wait_for(lambda: history(f)[1]["on_disk"], 10, "the folder to be taken")
    since = f"from={today - datetime.timedelta(days=88):%Y-%m-%dT%H:%M:%SZ}&step=24h"

    def leave(count):
        for order in itertools.islice(itertools.permutations(["task", "client", "rank", "host", "model"]), count):
            conn = http.client.HTTPConnection("127.0.0.1", f.port)
            conn.request("GET", f"/internal/stats/history?{since}&by={','.join(order)}")
            yield conn

    gone = list(leave(20))
    time.sleep(0.3)
    for conn in gone:
        conn.close()
    start = time.monotonic()
    status, got = history(f, "by=host,task")  # which nobody has asked before
    took = time.monotonic() - start
    f.check("a question after 20 that nobody waits for is answered soon", status == 200 and took < 2, f"{took:.1f}s, {status}")
    f.check("with the days before", sum(g["count"] for g in got["groups"]) > 0, got)

    start = time.monotonic()
    conn = next(leave(1))
    f.check("one of them takes a while", conn.getresponse().status == 200)
    conn.close()
    whole = time.monotonic() - start

    waiting = list(leave(6))
    answers = [conn.getresponse() for conn in waiting]
    codes = [r.status for r in answers]
    f.check("of many at once some are told to come back", set(codes) <= {200, 503} and 200 in codes
            and all(r.headers.get("Retry-After") for r in answers if r.status == 503), codes)
    for conn in waiting:
        conn.close()
    memory = int(re.search(r"VmHWM:\s+(\d+)", pathlib.Path(f"/proc/{f.proc.pid}/status").read_text())[1]) // 1024 if sys.platform == "linux" else 0

    f.send([user("the last one")])
    busy = list(leave(10))
    time.sleep(0.3)
    start = time.monotonic()
    f.proc.send_signal(signal.SIGTERM)
    f.proc.wait(20)
    stopped = time.monotonic() - start
    for conn in busy:
        conn.close()
    f.check("a stop does not wait for them", stopped < 1, f"{stopped:.1f}s")
    written = folder / f"history-v2-{datetime.datetime.now(datetime.timezone.utc):%Y-%m-%d}.jsonl"
    log = (f.dir / "olla.log").read_text()
    f.check("and writes all", written.exists() and '"m"' in written.read_text() and "not written completely" not in log)
    print(f"      history_questions: {size >> 20} MB of files read in {whole:.1f}s, {took:.2f}s after 20 that left, stopped in {stopped:.2f}s, at most {memory} MB of memory", flush=True)


def scenario_history_full_disk(f):
    """A disk without any room, which is a small one in a mount namespace of its own."""
    alone = ["unshare", "--user", "--map-root-user", "--mount"]
    if not shutil.which("unshare") or subprocess.run([*alone, "mount", "-t", "tmpfs", "none", str(f.dir)], capture_output=True).returncode != 0:
        f.check("needs mount namespaces for everybody", None)
        return
    a = Mock(f, "a", ["m"], "m", tps=1000)
    disk, real = f.dir / "disk", f.olla_bin
    disk.mkdir()
    wrapper = f.dir / "full.sh"
    wrapper.write_text(f"#!/bin/sh\nmount -t tmpfs -o size=64k none {disk} && mkdir {disk}/h && head -c 1M /dev/zero > {disk}/fill 2>/dev/null\n"
                       f"exec {real} \"$@\"\n")
    wrapper.chmod(0o700)
    f.olla_bin = str(f.dir / "start.sh")
    pathlib.Path(f.olla_bin).write_text(f"#!/bin/sh\nexec {' '.join(alone)} {wrapper} \"$@\"\n")
    os.chmod(f.olla_bin, 0o700)
    f.start_olla([endpoint(a, 100, 8, ["m"])], history_folder=str(disk / "h"))
    ok = [f.send([user(f"full {i}")]).status for i in range(3)]
    f.check("the numbers are there in memory", len(history(f)[1]["groups"]) == 1)
    f.proc.send_signal(signal.SIGTERM)
    f.proc.wait(20)
    lines = [line for line in (f.dir / "olla.log").read_text().splitlines() if "no space left" in line]
    once = all(sum(what in line for line in lines) == 1 for what in ("history of requests", "which models the endpoints have"))
    f.check("requests go on with a full disk, with one warning for each thing that is lost", ok == [200] * 3 and once and len(lines) == 2 and f.proc.returncode == 0,
            (ok, lines, f.proc.returncode))


SCENARIOS = {n.removeprefix("scenario_"): fn for n, fn in list(globals().items()) if n.startswith("scenario_")}


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("olla", help="path to the olla binary to test")
    ap.add_argument("--mock", help="path to a built ollamock (built with go when omitted)")
    ap.add_argument("--old-peer", help="path to an older olla binary, to run as the peer of the tested one")
    ap.add_argument("--only", action="append", choices=SCENARIOS, help="run only this scenario (repeatable)")
    ap.add_argument("--keep-logs", action="store_true", help="keep process logs even when everything passes")
    opts = ap.parse_args()
    opts.olla = str(pathlib.Path(opts.olla).resolve(strict=True))
    if opts.old_peer:
        opts.old_peer = str(pathlib.Path(opts.old_peer).resolve(strict=True))
    opts.workdir = tempfile.mkdtemp(prefix="olla-fleet-")
    if opts.mock:
        opts.mock = str(pathlib.Path(opts.mock).resolve(strict=True))
    else:
        opts.mock = os.path.join(opts.workdir, "ollamock")
        subprocess.run(["go", "build", "-o", opts.mock, "./test/cmd/ollamock"], cwd=REPO, check=True)

    results, failures, lock = [], set(), threading.Lock()

    def report(scenario, label, ok, detail=""):
        status = "SKIP" if ok is None else "PASS" if ok else "FAIL"
        with lock:
            results.append(status)
            if ok is not None and not ok:
                failures.add(scenario)
            note = f"  [{detail}]" if detail != "" and status != "PASS" else ""
            print(f"{status}  {scenario}: {label}{note}", flush=True)

    def run(name):
        fleet = Fleet(opts, name, report)
        try:
            SCENARIOS[name](fleet)
        except Exception as e:  # a broken scenario must not hide the others
            fleet.check("scenario completed", False, f"{type(e).__name__}: {e}")
        finally:
            fleet.shutdown()
        if name in failures:
            print(f"      {name}: logs in {fleet.dir}", flush=True)
        elif not opts.keep_logs:
            shutil.rmtree(fleet.dir, ignore_errors=True)

    start = time.monotonic()
    names = opts.only or list(SCENARIOS)
    with ThreadPoolExecutor(len(names)) as pool:
        list(pool.map(run, names))

    failed = results.count("FAIL")
    print(f"\n{results.count('PASS')} passed, {failed} failed, {results.count('SKIP')} skipped"
          f" in {time.monotonic() - start:.0f}s")
    if failed or opts.keep_logs:
        print(f"Logs: {opts.workdir}")
    else:
        shutil.rmtree(opts.workdir)
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())

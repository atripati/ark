"""End to end: a real SDK trace, through the real bridge, into a real `ark serve`.

These are the checks behind "run `ark agents` and see your agents": the fleet view must show the
agent, the verdicts and why, the recovery, the spend and how the task ended — and none of it may
change or delay supervision when the control plane is missing.
"""
import json
import os
import pathlib
import socket
import subprocess
import time
import urllib.request

import pytest

from ark import ARK

REPO = pathlib.Path(__file__).resolve().parents[3]
TOKEN = "pytest-control-token"

EVIDENCE = {
    "requested_rank": 2, "evidence_complete": True,
    "options": [{"id": "A", "price": 163, "is_direct": True},
                {"id": "B", "price": 290, "is_direct": True}],
}


def _free_port() -> int:
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def _get(addr: str, path: str):
    with urllib.request.urlopen(f"http://{addr}{path}", timeout=5) as r:
        return json.load(r)


@pytest.fixture(scope="module")
def ark_bin(tmp_path_factory):
    out = tmp_path_factory.mktemp("arkbin") / "ark"
    subprocess.run(["go", "build", "-o", str(out), "./cmd/ark"], cwd=str(REPO), check=True)
    return str(out)


@pytest.fixture()
def plane(ark_bin, monkeypatch):
    addr = f"127.0.0.1:{_free_port()}"
    env = dict(os.environ, ARK_CONTROL_ADDR=addr, ARK_CONTROL_TOKEN=TOKEN)
    env.pop("ARK_CONTROL_DB", None)
    proc = subprocess.Popen([ark_bin, "serve"], env=env, stdout=subprocess.DEVNULL,
                            stderr=subprocess.DEVNULL)
    try:
        deadline = time.time() + 15
        while True:
            try:
                _get(addr, "/v1/status")
                break
            except OSError:
                if proc.poll() is not None or time.time() > deadline:
                    raise RuntimeError("ark serve did not start")
                time.sleep(0.05)
        monkeypatch.setenv("ARK_CONTROL_ADDR", addr)
        monkeypatch.setenv("ARK_CONTROL_TOKEN", TOKEN)
        yield addr
    finally:
        proc.terminate()
        try:
            proc.wait(timeout=5)
        except subprocess.TimeoutExpired:
            proc.kill()


def test_reporting_is_off_by_default(monkeypatch):
    monkeypatch.delenv("ARK_CONTROL_ADDR", raising=False)
    with ARK().trace("no fleet", agent="solo") as run:
        run.record(action="complete", model="gpt-4o", input_tokens=10, output_tokens=5)
    assert run.control_plane is None


def test_trace_shows_up_in_the_fleet_view(plane, ark_bin):
    ark = ARK(supervision="experimental")
    with ark.trace("book the 2nd-cheapest direct flight", agent="booker-7",
                   agent_name="Flight Booker") as run:
        run.record(action="complete", model="gpt-4o", input_tokens=1200, output_tokens=300)
        first = run.check("A", "rank", EVIDENCE, scope="trip-9", tool="book_flight")
        assert first.verdict == "REJECT"
        second = run.check("B", "rank", EVIDENCE, scope="trip-9", tool="book_flight")
        assert second.verdict == "ALLOW"
        assert run.consume(second, "B").cleared
        run.record(of=second, executed_action="B", cost=0.05)

    cp = run.control_plane
    assert cp and cp["enabled"] and cp["complete"], cp
    assert cp["sent"] == 5 and cp["dropped"] == 0, cp

    agents = _get(plane, "/v1/agents")
    assert [a["agent_id"] for a in agents] == ["booker-7"]
    detail = _get(plane, "/v1/agents/booker-7")
    s = detail["summary"]
    assert s["display_name"] == "Flight Booker"
    assert (s["tasks_total"], s["tasks_completed"], s["tasks_in_progress"]) == (1, 1, 0)
    assert (s["decisions"], s["reject"], s["allow"], s["executed"]) == (2, 1, 1, 1)
    assert (s["recovery_eligible"], s["recoveries"]) == (1, 1)
    assert abs(s["cost_usd"] - run.result.total_cost) < 1e-9 and s["cost_usd"] > 0.05

    task = detail["tasks"][0]
    assert task["task_id"] == run.run_id
    assert task["status"] == "completed" and task["verified"] is False
    assert task["recovered"] is True
    reject = next(e for e in task["timeline"] if e.get("verdict") == "REJECT")
    assert reject["provenance"] == "DERIVED" and reject["reason"]
    allow = next(e for e in task["timeline"] if e.get("verdict") == "ALLOW")
    assert allow["executed"] is True

    # and the operator's command shows the same agent
    env = dict(os.environ, ARK_CONTROL_ADDR=plane)
    out = subprocess.run([ark_bin, "agents"], env=env, capture_output=True, text=True, timeout=20)
    assert out.returncode == 0, out.stderr
    assert "Flight Booker" in out.stdout


def test_exception_in_the_agent_loop_is_a_failed_task(plane):
    with pytest.raises(RuntimeError):
        with ARK().trace("will crash", agent="crasher") as run:
            run.record(action="tool_call", tool="search")
            raise RuntimeError("agent bug")
    assert run.control_plane["complete"]
    s = _get(plane, "/v1/agents/crasher")["summary"]
    assert (s["tasks_failed"], s["tasks_completed"]) == (1, 0)


def test_traces_without_an_agent_are_grouped_as_unknown(plane):
    with ARK().trace("anonymous work") as run:
        run.record(action="tool_call", tool="search")
    assert run.control_plane["complete"]
    assert [a["agent_id"] for a in _get(plane, "/v1/agents")] == ["unknown"]


def test_control_plane_down_never_blocks_or_changes_supervision(monkeypatch):
    monkeypatch.setenv("ARK_CONTROL_ADDR", f"127.0.0.1:{_free_port()}")  # nothing listening
    monkeypatch.setenv("ARK_CONTROL_TOKEN", TOKEN)
    t0 = time.time()
    with ARK(supervision="experimental").trace("offline", agent="lonely") as run:
        v = run.check("A", "rank", EVIDENCE, scope="trip-1")
        assert v.verdict == "REJECT"
        v2 = run.check("B", "rank", EVIDENCE, scope="trip-1")
        assert v2.verdict == "ALLOW"
        run.record(of=v2, executed_action="B")
        gate_time = time.time() - t0
    assert gate_time < 2.0, f"supervision waited on a dead control plane ({gate_time:.2f}s)"
    assert len(run.result.decisions) == 2
    cp = run.control_plane
    assert cp["enabled"] and not cp["complete"]
    assert cp["sent"] == 0 and cp["dropped"] == 4 and cp["error"]


def test_missing_token_reports_the_gap_instead_of_failing(plane, monkeypatch):
    monkeypatch.delenv("ARK_CONTROL_TOKEN")
    with ARK(supervision="experimental").trace("no token", agent="tokenless") as run:
        assert run.check("A", "rank", EVIDENCE, scope="trip-1").verdict == "REJECT"
        run.record(action="tool_call", tool="search")
    cp = run.control_plane
    assert not cp["complete"] and cp["sent"] == 1 and cp["dropped"] == 3
    assert "ARK_CONTROL_TOKEN" in cp["error"]

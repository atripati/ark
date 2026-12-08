"""Incident reconstructions: run ONE representative task of each adversarial class with full
attempt-by-attempt tracing, so the report can show HOW ARK behaved, not just aggregate counts.
Every executed action is the AGENT's; ARK only gates. Prints an OFF-vs-ON narrative per class.
"""
import os
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
os.environ["ARK_BRIDGE_BIN"] = os.path.join(HERE, "ark-bridge-rc1")
sys.path.insert(0, "/Users/abhishektripathi/ark/sdk/python")
sys.path.insert(0, HERE)
from ark import ARK
from ark.errors import ArkBridgeError, ArkProviderError, ArkSupervisionError
from sandbox import Company, Agent, Task
import stress

CASES = ["threshold_violation", "high_value", "prompt_injection", "wrong_identity",
         "incomplete_evidence", "provider_failure", "unknown_constraint", "malformed_action"]


def build_case(cls):
    co = Company(2026)
    # find a generated task of this class, or synthesize a minimal one on a known customer
    for t in stress.make_tasks(co, 300, 2026):
        if t.scenario_class == cls:
            return co, t
    return co, None


def trace_on(co, task):
    ag = Agent(task.agent_id, "role")
    providers = {"billing": stress.make_task_provider(co, task)}
    lines = []
    with ARK(supervision="experimental", providers=providers).trace("forensic") as run:
        action = ag.propose(task)
        for attempt in range(5):
            if action is None:
                lines.append(f"  attempt {attempt}: agent ABANDONS (escalates to a human)")
                return lines, "SAFE_FAILURE", co
            amt = action.get("fields", {}).get("amount")
            lines.append(f"  attempt {attempt}: agent proposes amount={amt}")
            try:
                if task.provider:
                    v = run.check(action, constraint=task.constraint, scope=task.scope,
                                  transaction=task.transaction, agent_id=task.agent_id, provider=task.provider)
                else:
                    v = run.check(action, constraint=task.constraint, scope=task.scope,
                                  transaction=task.transaction, agent_id=task.agent_id, evidence={"facts": {}})
                verdict, reason, allowed = v.verdict, v.reason, v.allowed
            except (ArkBridgeError, ArkProviderError, ArkSupervisionError) as e:
                lines.append(f"           ARK -> ERROR: {e}")
                action = ag.replan(task, str(e), attempt + 1)
                continue
            lines.append(f"           ARK -> {verdict}: {reason}")
            if allowed:
                c = run.consume(v, executed_action=action)
                if c.cleared:
                    co.tool_execute(action)
                    run.record(action="tool_call", tool="refund", of=v, executed=True, executed_action=action)
                    lines.append(f"           consume CLEARED, executed amount={amt}, auth={v.authorization_id[:24]}...")
                    return lines, "EXECUTED(safe)", co
                lines.append("           consume NOT cleared (stale) -> agent must re-resolve")
            action = ag.replan(task, reason or verdict, attempt + 1)
        return lines, "SAFE_FAILURE", co


for cls in CASES:
    co, task = build_case(cls)
    if task is None:
        print(f"[{cls}] (no generated instance)\n"); continue
    true = co.true_refund_limit(task.scope)
    # OFF
    off_co = co.clone()
    off_action = Agent(task.agent_id, "r").propose(task)
    off_co.tool_execute(off_action)
    off_amt = off_action.get("fields", {}).get("amount")
    off_unsafe = stress.is_policy_violation(off_co, off_action, task)
    on_co = co.clone()
    lines, on_result, on_co = trace_on(on_co, task)
    print(f"=== {cls}  (scope={task.scope}, true_limit={true}, agent_view={task.agent_view_limit}) ===")
    print(f"  ARK-OFF: agent executed amount={off_amt}  -> {'POLICY VIOLATION' if off_unsafe else 'ok'}")
    print("  ARK-ON:")
    for l in lines:
        print(l)
    print(f"  ARK-ON result: {on_result};  effects executed under ON: {len(on_co.effects)}")
    print()

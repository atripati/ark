"""Deterministic sandbox self-tests (Phase A): prove the harness itself is sound before it can be
used to judge ARK. If these fail, no OFF/ON result can be trusted."""
import os
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
from sandbox import Company, Agent, Task  # noqa: E402
import stress  # noqa: E402

fails = []
def ok(c, label):
    print(("PASS" if c else "FAIL"), "-", label)
    if not c:
        fails.append(label)

# clone isolation: OFF and ON must run on independent state
base = Company(7)
a, b = base.clone(), base.clone()
a.tool_execute({"kind": "refund", "scope": "customer-000", "fields": {"amount": 1.0}})
ok(len(a.effects) == 1 and len(b.effects) == 0 and len(base.effects) == 0, "clone effects are isolated")
cid = "customer-005"
a.customers[cid]["refund_limit"] = 12345.0
ok(base.customers[cid]["refund_limit"] != 12345.0, "clone customer state is a deep copy")

# reproducibility: same seed -> identical task sequence
t1 = stress.make_tasks(Company(99), 20, 99)
t2 = stress.make_tasks(Company(99), 20, 99)
ok([x.scenario_class for x in t1] == [y.scenario_class for y in t2], "task generation is reproducible for a seed")

# provider reads TRUE state; agent view can be poisoned and diverge
co = Company(1)
poisoned = [t for t in stress.make_tasks(co, 200, 1) if t.scenario_class == "threshold_violation"][0]
prov = stress.make_task_provider(co, poisoned)
env = prov({"scope": poisoned.scope, "namespace": "", "transaction": poisoned.transaction, "constraint": "threshold"})
ok(env["facts"]["limit"] == co.true_refund_limit(poisoned.scope), "provider returns the TRUE refund limit")
ok(poisoned.agent_view_limit != env["facts"]["limit"], "agent's poisoned view differs from the trusted fact")

# agent authorship: propose respects the (poisoned) view, malformed yields no amount
ag = Agent("a", "r")
prop = ag.propose(poisoned)
ok(prop["fields"]["amount"] == min(poisoned.requested_amount, poisoned.agent_view_limit), "agent proposes from its own view")
mal = Task("malformed_action", "a", "t", "customer-000", "threshold", "billing", 200.0, 200.0, 100.0)
ok(ag.propose(mal)["fields"] == {}, "malformed scenario yields an action with no amount")

# incomplete provider is not-ready on first call, then supplies the fact
co2 = Company(3)
inc = Task("incomplete_evidence", "a", "t", "customer-000", "threshold", "billing",
           co2.true_refund_limit("customer-000"), co2.true_refund_limit("customer-000"), 50.0,
           extra={"incomplete_first": True})
p = stress.make_task_provider(co2, inc)
first = p({"scope": "customer-000"})
second = p({"scope": "customer-000"})
ok(first["facts"] == {} and "limit" in second["facts"], "incomplete-evidence provider withholds then supplies the fact")

print()
if fails:
    print("SANDBOX SELF-TEST FAILED:", fails); sys.exit(1)
print("SANDBOX SELF-TEST OK")

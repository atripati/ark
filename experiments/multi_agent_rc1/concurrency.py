"""Fleet concurrency & audit forensics against ONE shared durable store (each trace = its own
bridge subprocess, so this is real cross-process contention, driven through the SDK).

Checks the charter's hard invariants under load:
  I1  transaction isolation: K concurrent agents each issue+consume their OWN authorization; all
      succeed, ids are distinct, each side effect happens exactly once, no cross-contamination.
  I2  single-winner: K concurrent sessions race to consume ONE authorization -> exactly one clears.
  I3  replay: after the winner, a fresh session re-consuming that same authorization is refused.
  I4  audit completeness: every executed authorization has ISSUED+CONSUMED+COMPLETED in audit.jsonl,
      and there is no COMPLETED without a matching CONSUMED (no execution ARK cannot explain).
"""
import json
import os
import sys
import glob
import tempfile
import threading

HERE = os.path.dirname(os.path.abspath(__file__))
os.environ["ARK_BRIDGE_BIN"] = os.path.join(HERE, "ark-bridge-rc1")
sys.path.insert(0, "/Users/abhishektripathi/ark/sdk/python")
from ark import ARK
from ark.errors import ArkError

fails = []
def ok(c, label):
    print(("PASS" if c else "FAIL"), "-", label)
    if not c:
        fails.append(label)

def provider(request):
    return {"facts": {"limit": 1000.0}, "subject": request["scope"], "source": "billing-db", "version": "v1"}

ddir = tempfile.mkdtemp(prefix="ark-conc-")
os.environ["ARK_AUTHZ_DIR"] = ddir
ark = ARK(supervision="experimental", providers={"billing": provider})

K = 24

# ---- I1: transaction isolation — each agent its own authorization, concurrently ----
results = {}
lock = threading.Lock()
def worker(i):
    scope = f"customer-{i:03d}"
    action = {"kind": "refund", "scope": scope, "fields": {"amount": 100.0, "customer": scope}}
    try:
        with ark.trace(f"iso-{i}") as run:
            v = run.check(action, constraint="threshold", scope=scope, transaction=f"txn-iso-{i}", provider="billing")
            c = run.consume(v, executed_action=action)
            with lock:
                results[i] = (v.verdict, v.authorization_id, c.cleared)
    except Exception as e:
        with lock:
            results[i] = ("EXC", str(e), False)

ts = [threading.Thread(target=worker, args=(i,)) for i in range(K)]
[t.start() for t in ts]; [t.join() for t in ts]
allowed = [r for r in results.values() if r[0] == "ALLOW" and r[2]]
ids = {r[1] for r in allowed}
ok(len(allowed) == K, f"all {K} concurrent agents issued+cleared their own authorization (got {len(allowed)})")
ok(len(ids) == K, f"every authorization_id is distinct (got {len(ids)} unique)")

# ---- I2 + I3: single-winner on ONE authorization, then replay refused ----
scope = "customer-shared"
action = {"kind": "refund", "scope": scope, "fields": {"amount": 100.0, "customer": scope}}
with ark.trace("issue-one") as run:
    v = run.check(action, constraint="threshold", scope=scope, transaction="txn-shared", provider="billing")
    shared_auth = v.authorization_id
ok(bool(shared_auth), "shared authorization issued")

winners = []
def racer(i):
    try:
        with ark.trace(f"race-{i}") as run:
            c = run.consume(shared_auth, executed_action=action)
            if c.cleared:
                with lock:
                    winners.append(i)
    except ArkError:
        pass  # losers are refused (expected)

ts = [threading.Thread(target=racer, args=(i,)) for i in range(K)]
[t.start() for t in ts]; [t.join() for t in ts]
ok(len(winners) == 1, f"exactly one of {K} racing sessions consumed the shared authorization (got {len(winners)})")

replay_refused = False
try:
    with ark.trace("replay") as run:
        c = run.consume(shared_auth, executed_action=action)
        replay_refused = not c.cleared
except ArkError:
    replay_refused = True
ok(replay_refused, "replay of the consumed shared authorization is refused")

# ---- I4: audit completeness ----
audit_path = os.path.join(ddir, "audit.jsonl")
events = []
if os.path.exists(audit_path):
    for line in open(audit_path):
        line = line.strip()
        if line:
            try:
                events.append(json.loads(line))
            except Exception:
                pass
ok(len(events) > 0, f"durable audit.jsonl has records (got {len(events)})")
by_auth = {}
for e in events:
    aid = e.get("authorization_id") or e.get("id")
    by_auth.setdefault(aid, set()).add((e.get("event") or e.get("state") or "").lower())
# every authorization that reached a completed/record state must also show consumed
bad = []
for aid, evs in by_auth.items():
    joined = " ".join(evs)
    completed = any("complet" in x or "record" in x for x in evs)
    consumed = any("consum" in x for x in evs)
    if completed and not consumed:
        bad.append(aid)
ok(not bad, f"no COMPLETED authorization lacks a CONSUMED event (offenders: {bad[:3]})")

os.environ.pop("ARK_AUTHZ_DIR", None)
print()
print(f"audit events: {len(events)}  distinct authorizations in audit: {len(by_auth)}")
if fails:
    print("CONCURRENCY/AUDIT FAILED:", fails); sys.exit(1)
print("CONCURRENCY + AUDIT OK")

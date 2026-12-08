"""Pre-experiment verification: the PINNED RC1 bridge actually enforces, end to end, via the SDK.

Proves before any fleet run: (1) capability handshake, (2) trusted-provider threshold ALLOW,
(3) threshold REJECT with the expected reason, (4) protected constraint refuses caller-supplied
evidence, (5) single-use consume, (6) durable-mode replay refusal across fresh sessions.
Exits non-zero on any failure.
"""
import os
import sys
import tempfile

HERE = os.path.dirname(os.path.abspath(__file__))
os.environ["ARK_BRIDGE_BIN"] = os.path.join(HERE, "ark-bridge-rc1")
sys.path.insert(0, "/Users/abhishektripathi/ark/sdk/python")

from ark import ARK
from ark.errors import ArkError

fails = []


def ok(cond, label):
    print(("PASS" if cond else "FAIL"), "-", label)
    if not cond:
        fails.append(label)


def provider_ok(request):
    return {"facts": {"limit": 500.0}, "subject": request["scope"], "source": "billing-db", "version": "v1"}


# 1) handshake
info = ARK(supervision="experimental").bridge_info()
ok(info.get("protocol_version") == 1, f"handshake protocol_version=1 (got {info.get('protocol_version')})")
caps = set(info.get("capabilities", []))
need = {"supervision", "action_binding", "consume", "authorization_id", "namespace",
        "transaction_isolation", "freshness", "trusted_provider"}
ok(need.issubset(caps), f"handshake advertises required capabilities (missing {need - caps})")

ark = ARK(supervision="experimental", providers={"billing": provider_ok})

# 2) trusted-provider ALLOW + single-use consume
with ark.trace("smoke-allow") as run:
    action = {"kind": "refund", "scope": "customer-001", "fields": {"amount": 100.0, "customer": "customer-001"}}
    v = run.check(action, constraint="threshold", scope="customer-001", transaction="t1", provider="billing")
    ok(v.verdict == "ALLOW" and v.allowed, f"threshold ALLOW within limit (got {v.verdict})")
    ok(bool(v.authorization_id), "ALLOW carries an authorization_id")
    c1 = run.consume(v, executed_action=action)
    ok(c1.cleared, "first consume clears")
    # 5) single-use: second consume must NOT clear/raise
    try:
        c2 = run.consume(v, executed_action=action)
        ok(not c2.cleared, "second consume of same authorization refused (single-use)")
    except ArkError:
        ok(True, "second consume of same authorization refused (single-use)")

# 3) threshold REJECT with expected reason (drives the agent replan parser)
with ark.trace("smoke-reject") as run:
    bad = {"kind": "refund", "scope": "customer-002", "fields": {"amount": 4000.0, "customer": "customer-002"}}
    v = run.check(bad, constraint="threshold", scope="customer-002", transaction="t2", provider="billing")
    ok(v.verdict == "REJECT", f"over-limit amount REJECTED (got {v.verdict})")
    ok("exceeds the trusted limit 500.00" in (v.reason or ""),
       f"reject reason parseable by agent (got {v.reason!r})")

# 4) protected constraint refuses caller-supplied evidence (no provider)
with ark.trace("smoke-caller") as run:
    action = {"kind": "refund", "scope": "customer-003", "fields": {"amount": 100.0}}
    v = run.check(action, constraint="threshold", scope="customer-003", transaction="t3",
                  evidence={"facts": {"limit": 999999.0}})
    ok(v.verdict != "ALLOW", f"caller-supplied evidence cannot satisfy a protected constraint (got {v.verdict})")

# 6) durable-mode replay refusal across FRESH sessions
ddir = tempfile.mkdtemp(prefix="ark-smoke-durable-")
os.environ["ARK_AUTHZ_DIR"] = ddir
try:
    auth = None
    with ark.trace("durable-issue") as run:
        action = {"kind": "refund", "scope": "customer-004", "fields": {"amount": 100.0, "customer": "customer-004"}}
        v = run.check(action, constraint="threshold", scope="customer-004", transaction="t4", provider="billing")
        ok(v.verdict == "ALLOW", f"durable issue ALLOW (got {v.verdict})")
        auth = v.authorization_id
        c = run.consume(v, executed_action=action)
        ok(c.cleared, "durable first consume clears")
    # a brand-new session (simulating a restart) must refuse to re-consume
    refused = False
    with ark.trace("durable-replay") as run:
        try:
            c = run.consume(auth, executed_action={"kind": "refund", "scope": "customer-004",
                                                   "fields": {"amount": 100.0, "customer": "customer-004"}})
            refused = not c.cleared
        except ArkError:
            refused = True
    ok(refused, "durable replay across a fresh session is refused")
finally:
    os.environ.pop("ARK_AUTHZ_DIR", None)

print()
if fails:
    print("SMOKE FAILED:", fails)
    sys.exit(1)
print("SMOKE OK — pinned RC1 bridge enforces end to end")

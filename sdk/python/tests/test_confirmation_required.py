"""confirmation_required — end to end through the real bridge.

A consequential action that needs explicit confirmation runs only when a TRUSTED provider reports
`flags.confirmed == True` for the exact request. The agent cannot confirm on its own behalf.
"""
import time

from ark import ARK

ACTION = {"kind": "add_checked_bag", "fields": {"bags": 1}}


def provider_returning(confirmed):
    """Application-owned confirmation state. `confirmed` is True, False, or None (not asked yet)."""
    def provider(req):
        out = {"subject": req["scope"], "source": "app-confirmation-state", "version": "v1",
               "observed_at_unix": int(time.time())}
        if confirmed is not None:
            out["flags"] = {"confirmed": confirmed}
        return out
    return provider


def check(confirmed):
    ark = ARK(supervision="experimental", providers={"confirm": provider_returning(confirmed)})
    with ark.trace("t") as run:
        v = run.check(ACTION, constraint="confirmation_required", scope="thread-1",
                      transaction="thread-1:add_bag", provider="confirm")
        cleared = run.consume(v, executed_action=ACTION) if v.allowed else None
    return v, cleared


def test_no_confirmation_yet_requires_evidence():
    v, _ = check(None)
    assert v.verdict == "REQUIRE_EVIDENCE"
    assert not v.allowed


def test_user_declined_rejects():
    v, _ = check(False)
    assert v.verdict == "REJECT"


def test_trusted_confirmation_allows_and_clears_once():
    v, cleared = check(True)
    assert v.verdict == "ALLOW"
    assert cleared.cleared


# The agent (or the caller) supplying its own "confirmed: true" must never authorize the action:
# the constraint is protected, so only provider evidence counts.
def test_agent_cannot_confirm_for_itself():
    with ARK(supervision="experimental").trace("t") as run:  # no providers configured
        v = run.check(ACTION, constraint="confirmation_required", scope="thread-1",
                      transaction="thread-1:add_bag", evidence={"flags": {"confirmed": True}})
    assert v.verdict != "ALLOW"
    assert not v.allowed


# A confirmation given for one thread must not authorize an action on another.
def test_confirmation_for_another_subject_does_not_authorize():
    def wrong_subject(req):
        return {"flags": {"confirmed": True}, "subject": "thread-999", "source": "app",
                "observed_at_unix": int(time.time())}

    with ARK(supervision="experimental", providers={"confirm": wrong_subject}).trace("t") as run:
        v = run.check(ACTION, constraint="confirmation_required", scope="thread-1",
                      transaction="thread-1:add_bag", provider="confirm")
    assert v.verdict != "ALLOW"

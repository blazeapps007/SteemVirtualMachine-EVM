"""Mirrors oracle/go/relayer/late_attest_test.go."""

from __future__ import annotations

from datetime import datetime, timezone

from steemvm_oracle.relayer import deposit_wants_attestation

ME = "steemvaloper1me"
NOW = datetime(2026, 11, 25, 12, tzinfo=timezone.utc)
RECENT, OLD = "2026-11-25T11:59:00", "2026-11-24T11:59:59"
MINE = [{"validator_address": ME}]
OTHERS = [{"validator_address": "steemvaloper1other"}]


def test_deposit_wants_attestation():
    for status, conf, ts, want in [
        ("PENDING", OTHERS, RECENT, True),
        ("PENDING", OTHERS, OLD, True),
        ("PENDING", MINE, RECENT, False),
        ("MINTED", OTHERS, RECENT, True),
        ("MINTED", MINE, RECENT, False),
        ("MINTED", OTHERS, OLD, False),
        ("MINTED", OTHERS, "t", False),
        ("UNCLAIMABLE", OTHERS, RECENT, True),
        ("EXPIRED", OTHERS, RECENT, False),
    ]:
        dep = {"status": f"DEPOSIT_STATUS_{status}", "validator_confirmations": conf}
        assert deposit_wants_attestation(dep, ts, ME, NOW) is want, (status, ts)

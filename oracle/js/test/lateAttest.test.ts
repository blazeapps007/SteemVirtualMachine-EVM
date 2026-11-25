// Mirrors oracle/go/relayer/late_attest_test.go.
import assert from "node:assert/strict";
import { test } from "node:test";

import { depositWantsAttestation } from "../src/relayer";

test("which recorded deposits are still attested", () => {
  const me = "steemvaloper1me";
  const now = Date.parse("2026-11-25T12:00:00Z");
  const [recent, old] = ["2026-11-25T11:59:00", "2026-11-24T11:59:59"];
  const mine = [{ validator_address: me }];
  const others = [{ validator_address: "steemvaloper1other" }];
  const cases: [string, { validator_address: string }[], string, boolean][] = [
    ["PENDING", others, recent, true],
    ["PENDING", others, old, true],
    ["PENDING", mine, recent, false],
    ["MINTED", others, recent, true],
    ["MINTED", mine, recent, false],
    ["MINTED", others, old, false],
    ["MINTED", others, "t", false],
    ["UNCLAIMABLE", others, recent, true],
    ["EXPIRED", others, recent, false],
  ];
  for (const [status, conf, ts, want] of cases) {
    const d = { status: `DEPOSIT_STATUS_${status}`, validator_confirmations: conf };
    assert.equal(depositWantsAttestation(d, ts, me, now), want, `${status} ${ts}`);
  }
});

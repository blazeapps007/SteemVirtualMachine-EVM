#!/usr/bin/env bash
# Copies the contracts' ABIs from forge's output to oracle/evmbridge/abi, which every oracle client uses.
# Run it after ./forge.sh build when a contract's interface changed. Needs node.
set -euo pipefail
cd "$(dirname "$0")"
node -e '
const fs = require("fs");
const files = { SvmBridgeHub: "Hub", SvmBridgeSets: "Sets", SvmBridgeRpcs: "Rpcs", SvmBridgeTokens: "Tokens", SvmBridgeCustody: "Custody", BridgeMinter: "Minter", BridgeVault: "Vault", WrappedToken: "Token" };
for (const [f, n] of Object.entries(files)) {
  const abi = JSON.parse(fs.readFileSync(`out/${f}.sol/${f}.json`, "utf8")).abi;
  fs.writeFileSync(`../../oracle/evmbridge/abi/${n}.json`, "[\n" + abi.map((e) => JSON.stringify(e)).join(",\n") + "\n]\n");
}'

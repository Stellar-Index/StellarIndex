# pyth_onchain test data

`contractspecv0-54eabcc1…3a44.json` is the consumer store WASM's `contractspecv0` section, verbatim,
captured on 2026-11-29 (mainnet tip ≈ ledger 65,725,150) with stellar-cli 28.1.0:

```sh
stellar contract info interface --network mainnet \
  --wasm-hash 54eabcc15174841d9174bd995463690f906d53a4a148c6b9090dd99803693a44 \
  --output json-formatted
```

The same command with `--contract-id CASCOPETQOWD345ZXVCIM5MCH5KOX4COKTZQIRGMISR5DHCV5SW5SLMQ` returned
byte-identical output, so it is the spec of the WASM that contract runs. It is the evidence for the
`PricePushed` tuple names ("sample admitted"), the `push_pyth_lazer` argument order, and the
`PythLazer` / `PythLazerEma` definition variants. `TestContractSpecPinsTupleAndVariants` reads it.

`lake-op-args-samples.json` holds two `price_pushed` rows from `stellar.contract_events` (r1 lake,
2026-11-29), verbatim, with `op_args_xdr` as ClickHouse renders `Array(String)` in TSV. Every one of
the 2,326 `price_pushed` rows of the three days before carried exactly three call args.
`TestDecoder_LakeRowsWithRealCallArgs` decodes them directly and through `soroban_events`.

#!/bin/bash
# Compares the liveness lookup's two key-passing forms on KEYS sampled existing keys: the key list inlined in the query text
# against the external table internal/storage/clickhouse/ttl_liveness.go sends. Read-only. Writes both ordered results to
# OUT as before.json / after.json ({"rows": [...]}) and exits 1 if they differ.
# Usage: ch-ttl-lookup-compare.sh [KEYS=5000] [OUT=/tmp/ttl-lookup-compare]
set -euo pipefail
KEYS="${1:-5000}"
OUT="${2:-/tmp/ttl-lookup-compare}"
CH="${CLICKHOUSE_CLIENT:-clickhouse-client --port 9300}"
SETTINGS="SETTINGS max_threads = 4, max_memory_usage = 8000000000"
SELECT="SELECT lower(hex(key_hash)) AS key_hash_hex, argMax(live_until, version) AS live_until FROM stellar.ttl_live_until"
mkdir -p "$OUT"

$CH -q "SELECT lower(hex(key_hash)) FROM stellar.ttl_live_until WHERE cityHash64(key_hash) % 30000 = 0 LIMIT $KEYS SETTINGS max_threads = 4 FORMAT TSVRaw" > "$OUT/keys.tsv"

python3 - "$OUT" "$SELECT" "$SETTINGS" <<'PY'
import sys
out, select, settings = sys.argv[1:4]
keys = open(out + '/keys.tsv').read().split()
open(out + '/before.sql', 'w').write(
    "%s WHERE key_hash IN (SELECT toFixedString(unhex(arrayJoin(_CAST(%s, 'Array(String)'))), 32)) "
    "GROUP BY key_hash ORDER BY key_hash_hex %s FORMAT JSONEachRow;\n" % (select, str(keys), settings))
PY
$CH --max_query_size 100000000 --multiquery < "$OUT/before.sql" > "$OUT/before.ndjson"
$CH --query "$SELECT WHERE key_hash IN (SELECT toFixedString(unhex(h), 32) FROM ttl_key_hashes) GROUP BY key_hash ORDER BY key_hash_hex $SETTINGS FORMAT JSONEachRow" \
  --external --file="$OUT/keys.tsv" --name=ttl_key_hashes --structure='h String' > "$OUT/after.ndjson"

python3 - "$OUT" <<'PY'
import json, sys
out = sys.argv[1]
rows = {}
for name in ('before', 'after'):
    rows[name] = [json.loads(line) for line in open('%s/%s.ndjson' % (out, name))]
    json.dump({'rows': rows[name]}, open('%s/%s.json' % (out, name), 'w'))
print('before %d rows, after %d rows' % (len(rows['before']), len(rows['after'])))
if rows['before'] != rows['after']:
    sys.exit('ch-ttl-lookup-compare: FAIL — the two forms returned different rows')
print('ch-ttl-lookup-compare: OK — identical rows')
PY

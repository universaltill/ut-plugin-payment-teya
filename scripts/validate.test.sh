#!/usr/bin/env bash
# validate.sh must refuse a connect block that the cloud's parser refuses
# (ut-cloud pkg/manifest/connect.go): there, one bad block stops every provider.
set -uo pipefail
cd "$(dirname "$0")/.."
tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
fail=0
check() { # name, python that changes m, text the refusal must hold ("" = must pass)
  python3 - "$tmp/m.json" "$2" <<'PY'
import json, sys
m = json.load(open("manifest.json")); c = m["connect"]
exec(sys.argv[2])
json.dump(m, open(sys.argv[1], "w"))
PY
  out=$(scripts/validate.sh "$tmp/m.json" 2>&1); rc=$?
  if [ -z "$3" ]; then ok=$([ $rc -eq 0 ] && echo y); else ok=$([ $rc -ne 0 ] && grep -qF "$3" <<<"$out" && echo y); fi
  if [ "$ok" = y ]; then echo "ok   [$1]"; else echo "FAIL [$1] rc=$rc: $out"; fail=1; fi
}
check "the shipped manifest" "pass" ""
check "nine query names" 'c["relay"]["payment_list"]["query"] = ["q%d" % i for i in range(9)]' "at most 8 query names"
check "bad query name" 'c["relay"]["payment_list"]["query"] = ["Merchant-Ref"]' "query name"
check "body too big" 'c["relay"]["payment_start"]["body_max"] = 16385' "body_max"
check "GET with a body" 'c["relay"]["payment_list"]["body_max"] = 10' "GET"
check "no role" 'c["relay"]["refund"]["roles"] = []' "roles"
check "code life too short" 'c["pairing"]["ttl_s"] = 30' "ttl_s"
check "key the parser does not know" 'c["pairing"]["expires_after"] = "/x"' "unknown key"
check "unknown relay key" 'c["relay"]["refund"]["note"] = "x"' "unknown key"
check "too many body fields" 'c["relay"]["payment_start"]["body_fields"] = ["/f%d" % i for i in range(33)]' "body_fields"
exit $fail

#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")"
python3 -I history-read-test.py
work=$1
[[ $work == /tmp/cdrop-rehearse.* && -S $work/.s.PGSQL.5432 ]]
env -i PATH="$PATH" createdb -h "$work" -U postgres history_fixture
env -i PATH="$PATH" psql -Xqw -v ON_ERROR_STOP=1 -h "$work" -U postgres -d history_fixture -f history-fixture.sql
archive=(python3 -I history.py --host "$work" --database history_fixture --user postgres)
"${archive[@]}" --org alpha --output "$work/a.gz"
if "${archive[@]}" --org beta --output "$work/a.gz" 2>/dev/null; then exit 1; fi
if "${archive[@]}" --org unknown --output "$work/b.gz" 2>/dev/null; then exit 1; fi
[[ ! -e $work/b.gz ]]
python3 -I - "$work/a.gz" <<'PY'
import gzip, json, sys
with gzip.open(sys.argv[1]) as f:
    assert json.loads(next(f)) == {'org':'alpha', 'version':1}
    def table(name, count):
        assert json.loads(next(f)) == {'table':name, 'count':count}
        rows = [json.loads(next(f)) for _ in range(count)]
        assert all(r['org']=='alpha' for r in rows)
        return rows
    messages = table('messages', 2)
    assert messages[0]['body'] == 'First line\nSecond line\twith a tab'
    assert messages[1]['recipient_kind'] == 'group'
    assert json.loads(table('web_messages', 1)[0]['payload'])[0]['data']=='YQ=='
    assert table('message_receipts', 1)[0]['message']=='a0'
    journals = table('extension_log', 4)
    assert journals[0]['data']=='opaque|alpha\\v1\nnot JSON'
    assert [r['id'] for r in journals]==['j1','j2','j3','j4']
    assert not f.read()
PY

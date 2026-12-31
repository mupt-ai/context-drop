#!/usr/bin/env python3
"""Apply offline owner decisions to a v2 manifest with owners already assigned.

python3 review-memory.py --org ORG manifest.json decisions.json reviewed.json

Supply a trusted owner-reviewed JSON file (approval is not authenticated here):
{"org":"ORG","decisions":[
  {"session":"pi-11111111","owner":"u_00112233445566778899aabb",
   "approve_summary":true,"summary":"Exact owner-approved text"},
  {"session":"pi-22222222","owner":"u_00112233445566778899aabb",
   "approve_empty_memory":true}
]}
Every hire needs exactly one decision. Output must be a new file. Run the
native migration preflight separately for full manifest validation.
"""

import argparse
import json
import os
import re
import sys

LIMIT = 8 << 20


class Rejected(Exception):
    pass


def require(condition, reason):
    if not condition:
        raise Rejected(reason)


def unique_object(pairs):
    # Only canonical field names: Go also accepts case-folded aliases.
    result = {}
    for key, value in pairs:
        require(key.isascii() and key == key.lower() and key not in result,
                'duplicate or noncanonical JSON field')
        result[key] = value
    return result


def load(path):
    with open(path, 'rb') as source:
        raw = source.read(LIMIT + 1)
    require(len(raw) <= LIMIT, 'input exceeds 8 MiB')
    data = json.loads(raw.decode('utf-8'), object_pairs_hook=unique_object)
    require(isinstance(data, dict), 'expected JSON object')
    return data


def apply_reviews(manifest, review, org):
    require(org and org == org.strip() and not re.search(r'[\x00-\x1f\x7f-\x9f]', org)
            and manifest.get('org') == review.get('org') == org, 'invalid or mismatched org')
    domains = manifest.get('domains')
    require(type(manifest.get('version')) is int and manifest['version'] == 2
            and isinstance(manifest.get('excluded'), dict) and isinstance(domains, dict)
            and {'people', 'hires', 'groups', 'messages'} <= domains.keys(),
            'expected v2 manifest')
    for rows in domains.values():
        require(isinstance(rows, list) and all(isinstance(row, dict) and row.get('org') == org
                                               for row in rows), 'invalid or cross-org domain')

    people = set()
    for person in domains['people']:
        uid = person.get('id')
        require(isinstance(uid, str) and re.fullmatch(r'u_[0-9a-f]{24}', uid)
                and uid not in people, 'invalid or duplicate person')
        people.add(uid)
    require(people, 'no people')

    pending = {}
    for hire in domains['hires']:
        session = hire.get('session')
        require(isinstance(session, str) and re.fullmatch(r'pi-[0-9a-f]{8}', session)
                and session not in pending, 'invalid or duplicate hire')
        require(hire.get('owner') in people, 'unresolved hire owner')
        pending[session] = hire

    require(review.keys() == {'org', 'decisions'} and isinstance(review['decisions'], list),
            'invalid reviewer file')
    for decision in review['decisions']:
        require(isinstance(decision, dict), 'invalid decision')
        hire = pending.pop(decision.get('session'), None)
        require(hire is not None, 'duplicate or unknown decision')
        require(decision.get('owner') == hire['owner'], 'owner mismatch')
        if decision.keys() == {'session', 'owner', 'approve_empty_memory'}:
            require(decision['approve_empty_memory'] is True, 'reset not approved')
            hire['memory'] = ''
            hire['approve_empty_memory'] = True
        else:
            require(decision.keys() == {'session', 'owner', 'summary', 'approve_summary'}
                    and decision['approve_summary'] is True, 'expected one explicit approval')
            summary = decision['summary']
            require(isinstance(summary, str) and summary.strip() and '\0' not in summary
                    and len(summary.encode('utf-8')) <= 65536, 'invalid summary')
            hire['memory'] = summary
            hire.pop('approve_empty_memory', None)
    require(not pending, 'missing hire decision')


class Parser(argparse.ArgumentParser):
    def error(self, message):
        self.exit(2, 'invalid arguments; see --help\n')


def main():
    parser = Parser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument('--org', required=True)
    parser.add_argument('manifest')
    parser.add_argument('decisions')
    parser.add_argument('output')
    args = parser.parse_args()
    try:
        manifest = load(args.manifest)
        apply_reviews(manifest, load(args.decisions), args.org)
        data = json.dumps(manifest, ensure_ascii=False, allow_nan=False,
                          separators=(',', ':')).encode('utf-8') + b'\n'
        require(len(data) <= LIMIT, 'reviewed manifest exceeds 8 MiB')
        with open(args.output, 'xb', opener=lambda p, flags: os.open(p, flags, 0o600)) as out:
            out.write(data)
    except Rejected as error:
        sys.exit(str(error))
    except (ValueError, TypeError, RecursionError, OSError):
        sys.exit('invalid input or file error; output must be a new file')


if __name__ == '__main__':
    main()

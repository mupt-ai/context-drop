"""Offline Cloud SQL target check. Supply approved IDs, not values derived from stdin:

python3 deploy/native/verify-restore.py SOURCE_PROJECT:REGION:SOURCE_ID \
    TARGET_PROJECT:REGION:TARGET_ID projects/TARGET_PROJECT/global/networks/VPC \
    < target-instance.json

Input: one Cloud SQL Admin DatabaseInstance JSON snapshot. This cannot establish
freshness, routing isolation, emptiness or permissions. Follow restore.md separately.
"""

import ipaddress
import json
import re
import sys


CONNECTION = re.compile(
    r'([a-z][a-z0-9-]{4,28}[a-z0-9]):([a-z]+-[a-z]+[0-9]+):'
    r'([a-z](?:[a-z0-9-]{0,96}[a-z0-9])?)'
)
PRIVATE = tuple(map(ipaddress.IPv4Network, ('10.0.0.0/8', '172.16.0.0/12', '192.168.0.0/16')))


def require(condition, message):
    if not condition:
        sys.exit('FAIL: ' + message)


def unique_fields(pairs):
    obj = dict(pairs)
    require(len(obj) == len(pairs), 'duplicate metadata field')
    return obj


def identity(value):
    match = CONNECTION.fullmatch(value)
    require(match, 'expected project-id:region:instance-id')
    return match.groups()


def main(source, target, network):
    src_project, src_region, src_name = identity(source)
    project, region, name = identity(target)
    require(project != src_project, 'target must use a separate project')
    require(name != src_name, 'target must use a separate instance ID')
    require(region == src_region, 'regions must match')
    require(re.fullmatch(rf'projects/{project}/global/networks/[a-z](?:[a-z0-9-]{{0,61}}[a-z0-9])?', network),
            'expected a VPC in the target project')

    instance = json.load(sys.stdin, object_pairs_hook=unique_fields)
    require((instance['project'], instance['region'], instance['name'], instance['connectionName'])
            == (project, region, name, target), 'target identity mismatch')
    config = instance['settings']['ipConfiguration']
    require(config['privateNetwork'] == network, 'private network mismatch')
    require(config['ipv4Enabled'] is False, 'public IPv4 must be explicitly disabled')
    require(config.get('authorizedNetworks', []) == [], 'authorized networks present')
    require(not instance.get('ipv6Address'), 'IPv6 address present')
    addresses = instance['ipAddresses']
    require(isinstance(addresses, list) and addresses, 'missing private address')
    for entry in addresses:
        require(entry['type'] == 'PRIVATE', 'non-private address type')
        address = entry['ipAddress']
        require(isinstance(address, str), 'invalid address')
        ip = ipaddress.IPv4Address(address)
        require(any(ip in block for block in PRIVATE), 'expected RFC 1918 address')
    print('PASS: target identity and private networking metadata match')


if __name__ == '__main__':
    if len(sys.argv) != 4:
        sys.exit(__doc__)
    try:
        main(*sys.argv[1:])
    except (ValueError, KeyError, TypeError, RecursionError, OSError):
        sys.exit('FAIL: malformed or incomplete target metadata')

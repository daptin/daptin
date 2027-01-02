#!/usr/bin/env python3
"""Configure an explicitly selected disposable Daptin stage through its APIs."""
import argparse
import ipaddress
import json
import os
import secrets
import time
import urllib.request

parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument('operation', choices=['init', 'configure', 'certificate'])
parser.add_argument('--url', default='http://127.0.0.1')
parser.add_argument('--state', required=True, help='private local credential/state file')
parser.add_argument('--email')
parser.add_argument('--hostname')
parser.add_argument('--public-ip')
parser.add_argument('--private-ip')
parser.add_argument('--turn-tls-port', type=int, choices=(443, 5349), default=5349)
parser.add_argument('--turn-max-port', type=int, default=49215,
                    help='last UDP relay port in the stage range starting at 49160')
args = parser.parse_args()
if not 49160 <= args.turn_max_port <= 49160 + 4095:
    parser.error('TURN relay range must contain 1 to 4096 ports starting at 49160')
state = {}
if os.path.exists(args.state):
    with open(args.state) as source:
        state = json.load(source)

def request(method, path, body=None, authenticated=True):
    headers = {'Content-Type': 'application/json'}
    if authenticated and state.get('token'):
        headers['Authorization'] = 'Bearer ' + state['token']
    data = None if body is None else json.dumps(body).encode()
    req = urllib.request.Request(args.url.rstrip('/') + path, data=data, method=method, headers=headers)
    with urllib.request.urlopen(req, timeout=180) as response:
        raw = response.read()
        return json.loads(raw) if raw else None

def action(table, name, attributes):
    return request('POST', '/action/' + table + '/' + name, {'attributes': attributes})

def create(table, attributes):
    return request('POST', '/api/' + table, {'data': {'type': table, 'attributes': attributes}})['data']['id']

def configure(key, value):
    data = value if isinstance(value, str) else json.dumps(value)
    req = urllib.request.Request(args.url.rstrip('/') + '/_config/backend/' + key,
        data=data.encode(), method='POST', headers={'Authorization': 'Bearer ' + state['token']})
    with urllib.request.urlopen(req, timeout=30) as response:
        response.read()

def restart():
    action('world', 'restart_daptin', {})
    time.sleep(3)
    deadline = time.monotonic() + 120
    while time.monotonic() < deadline:
        try:
            with urllib.request.urlopen(args.url.rstrip('/') + '/ready', timeout=2) as response:
                if response.status == 200: return
        except OSError: pass
        time.sleep(.2)
    raise TimeoutError('stage did not become ready')

if args.operation == 'init':
    if not args.email: parser.error('--email required')
    if not state:
        state = {'email': args.email, 'password': secrets.token_urlsafe(30)}
        request('POST', '/action/user_account/signup', {'attributes': {'email': state['email'], 'name': 'RTC stage operator', 'password': state['password'], 'passwordConfirm': state['password']}}, False)
        rows = request('POST', '/action/user_account/signin', {'attributes': {'email': state['email'], 'password': state['password']}}, False)
        state['token'] = next(row['Attributes']['value'] for row in rows if row['ResponseType'] == 'client.store.set' and row['Attributes']['key'] == 'token')
        action('world', 'become_an_administrator', {})
        time.sleep(4)
elif args.operation == 'configure':
    if not all([args.hostname, args.public_ip, args.private_ip]): parser.error('hostname and both IPs required')
    public, private = map(ipaddress.ip_address, [args.public_ip, args.private_ip])
    if public.version != private.version:
        parser.error('SFU and TURN relay addresses must use the same IP family')
    # IPv6 stages commonly have a directly assigned external address. Bind the
    # relay allocator to that family as well as the client-facing TLS socket.
    listen = f'[{private}]' if private.version == 6 else '0.0.0.0'
    addresses = list(dict.fromkeys([str(public), str(private)]))
    if not state.get('turn_credential'):
        state['turn_credential'] = create('credential', {'name': 'Native TURN stage', 'content': json.dumps({'turn_secret': secrets.token_hex(32)})})
    configure('hostname', args.hostname)
    configure('enable_https', 'true')
    configure('rtc.enabled', 'true')
    configure('rtc.config', {'udp_address': f'{listen}:7882', 'advertised_ips': addresses, 'session_seconds': 1800, 'setup_seconds': 30,
        'max_sessions': 64, 'max_bytes': 2*1024**3, 'egress_bps': 100000000, 'origins': ['https://' + args.hostname + ':6338'],
        'turn': {'public_ip': args.public_ip, 'hostname': args.hostname, 'listen': f'{listen}:3478', 'tls_listen': f'{listen}:{args.turn_tls_port}', 'min_port': 49160, 'max_port': args.turn_max_port, 'credential_id': state['turn_credential'],
            'peers': [f'{ip}/{public.max_prefixlen}' for ip in addresses]}})
    state['hostname'] = args.hostname
    restart()
else:
    if not args.hostname: parser.error('--hostname required')
    rows = request('GET', '/api/certificate?page[size]=100')['data']
    record = next((row for row in rows if row['attributes']['hostname'] == args.hostname), None)
    ref = record['id'] if record else create('certificate', {'hostname': args.hostname})
    if not record or record['attributes'].get('issuer') != 'acme':
        action('certificate', 'generate_acme_certificate', {'certificate_id': ref, 'email': state['email']})
    state['certificate'] = ref
    restart()
fd = os.open(args.state, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
os.fchmod(fd, 0o600)
with os.fdopen(fd, 'w') as file: json.dump(state, file)
print(json.dumps({'operation': args.operation, 'state_file': args.state, 'configured': True}))

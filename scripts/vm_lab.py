#!/usr/bin/env python3
"""Reproducible three-VM Ubuntu/systemd lab. No containers or VM deletion."""
import argparse
import concurrent.futures
import datetime as dt
import io
import json
import os
from pathlib import Path
import secrets
import socket
import subprocess
import tarfile
import threading
import time
import urllib.error
import urllib.request

ROOT = Path(os.environ.get('BARECLUSTER_ROOT', Path(__file__).resolve().parents[1]))
STATE = ROOT / 'state'
EVIDENCE = ROOT / 'artifacts/vm-demo'
NAMES = ['barecluster-vm1', 'barecluster-vm2', 'barecluster-vm3']
CTRL = 'http://lima-barecluster-vm1.internal:8080'
LAUNCH = {'executable': '/opt/barecluster/barecluster', 'args': ['workload']}
TOKEN = ''


def run(args, data=None, timeout=600):
    p = subprocess.run(args, input=data, stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=timeout)
    if p.returncode:
        msg = (p.stdout + p.stderr).decode(errors='replace')
        if TOKEN:
            msg = msg.replace(TOKEN, '<redacted>')
        raise RuntimeError(f'{args[0]} failed ({p.returncode}): {msg[-5000:]}')
    return p.stdout.decode(errors='replace')


def vm(name, script, data=None):
    return run(['limactl', 'shell', name, '--', 'sh', '-c', script], data)


def emit(message):
    line = dt.datetime.now(dt.timezone.utc).isoformat(timespec='seconds') + ' ' + message
    print(line, flush=True)
    EVIDENCE.mkdir(parents=True, exist_ok=True)
    with (EVIDENCE / 'transcript.txt').open('a') as f:
        f.write(line + '\n')


def init_token():
    global TOKEN
    STATE.mkdir(parents=True, exist_ok=True)
    path = STATE / 'vm-token.env'
    if not path.exists():
        fd = os.open(path, os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600)
        with os.fdopen(fd, 'w') as f:
            f.write(secrets.token_hex(32))
    TOKEN = path.read_text().strip()


def start_vm(name):
    rows = [json.loads(s) for s in run(['limactl', 'list', '--json']).splitlines() if s.strip()]
    found = next((v for v in rows if v['name'] == name), None)
    if found is None:
        emit('Creating Ubuntu VM ' + name)
        run(['limactl', 'start', '-y', '--name', name, '--plain', '--vm-type=vz', '--cpus=1',
             '--memory=1', '--disk=8', '--network=lima:user-v2', 'template:ubuntu-24.04'], timeout=900)
    elif found['status'] != 'Running':
        emit('Starting VM ' + name)
        run(['limactl', 'start', '-y', name], timeout=600)


def ip(name):
    value = vm(name, "hostname -I | awk '{print $1}'").strip()
    import ipaddress
    ipaddress.IPv4Address(value)
    return value


def deploy(name, index):
    controller = index == 1
    buffer = io.BytesIO()
    with tarfile.open(fileobj=buffer, mode='w') as archive:
        archive.add(ROOT / 'deploy', arcname='deploy')
        if controller:
            archive.add(ROOT / 'config', arcname='config')
        archive.add(ROOT / 'dist/barecluster-linux-arm64', arcname='dist/barecluster-linux-arm64')
    vm(name, 'mkdir -p /tmp/barecluster-install && tar -xf - -C /tmp/barecluster-install', buffer.getvalue())
    if controller:
        setup = """set -eu
systemctl disable --now barecluster-agent 2>/dev/null || true
cd /tmp/barecluster-install
sh deploy/install.sh controller dist/barecluster-linux-arm64
"""
        setup += "cat > /etc/barecluster/controller.env <<'ENV'\n" + f'CLUSTER_TOKEN={TOKEN}\nLISTEN=0.0.0.0:8080\nENV\n'
        setup += """chmod 600 /etc/barecluster/controller.env
# Remove the retired co-located agent from this managed lab's desired state.
if [ -f /var/lib/barecluster-controller/state.json ]; then
 systemctl stop barecluster-controller
 python3 - <<'MIGRATE'
import json, os
p='/var/lib/barecluster-controller/state.json'
with open(p) as f: state=json.load(f)
state.get('nodes',{}).pop('node1',None)
tmp=p+'.migration'
with open(tmp,'w') as f: json.dump(state,f)
os.chmod(tmp,0o600)
import pwd
u=pwd.getpwnam('barecluster');os.chown(tmp,u.pw_uid,u.pw_gid)
os.replace(tmp,p)
MIGRATE
fi
systemctl enable --now barecluster-controller
"""
        vm(name, 'sudo sh -s', setup.encode())
        emit(f'Deployed controller on {name} ({ip(name)})')
        return
    controller_ip = ip(NAMES[0])
    setup = """set -eu
systemctl disable --now barecluster-controller 2>/dev/null || true
# Clean only artifacts left by the former lab installer on these dedicated workers.
rm -rf /tmp/barecluster-install/config
rm -f /etc/barecluster/services.json
cd /tmp/barecluster-install
sh deploy/install.sh agent dist/barecluster-linux-arm64
"""
    setup += "cat > /etc/barecluster/agent.env <<'ENV'\n" + (
        f'CLUSTER_TOKEN={TOKEN}\nNODE_ID=node{index}\nLISTEN={ip(name)}:9091\n'
        f'ADVERTISE=http://lima-{name}.internal:9091\nCONTROLLER={CTRL}\n') + 'ENV\nchmod 600 /etc/barecluster/agent.env\n'
    # Persist a narrowly scoped filter across VM reboots. No host firewall changes.
    setup += '''if ! command -v iptables >/dev/null; then
  apt-get update -qq
  DEBIAN_FRONTEND=noninteractive apt-get install -y -qq iptables
fi
cat > /opt/barecluster/firewall.sh <<'FW'
#!/bin/sh
set -eu
iptables -N BARECLUSTER_AGENT 2>/dev/null || true
iptables -F BARECLUSTER_AGENT
iptables -A BARECLUSTER_AGENT -s 127.0.0.0/8 -j ACCEPT
'''
    setup += f'iptables -A BARECLUSTER_AGENT -s {controller_ip}/32 -j ACCEPT\n'
    setup += '''iptables -A BARECLUSTER_AGENT -j REJECT
iptables -C INPUT -p tcp --dport 9091 -j BARECLUSTER_AGENT 2>/dev/null || \\
  iptables -I INPUT -p tcp --dport 9091 -j BARECLUSTER_AGENT
# LISTEN uses IPv4 only; there is no IPv6 agent listener.
FW
chmod 755 /opt/barecluster/firewall.sh
cat > /etc/systemd/system/barecluster-firewall.service <<'UNIT'
[Unit]
Description=Restrict Barecluster agent to controller IP
Wants=network-online.target
After=network-online.target
Before=barecluster-agent.service
[Service]
Type=oneshot
ExecStart=/opt/barecluster/firewall.sh
RemainAfterExit=yes
[Install]
WantedBy=multi-user.target
UNIT
mkdir -p /etc/systemd/system/barecluster-agent.service.d
cat > /etc/systemd/system/barecluster-agent.service.d/firewall.conf <<'UNIT'
[Unit]
Requires=barecluster-firewall.service
After=barecluster-firewall.service
UNIT
systemctl daemon-reload
systemctl enable --now barecluster-firewall
systemctl restart barecluster-firewall
'''
    setup += 'systemctl enable --now barecluster-agent\nsystemctl restart barecluster-agent\n'
    vm(name, 'sudo sh -s', setup.encode())
    emit(f'Deployed agent on {name} ({ip(name)})')


def inventory():
    info = []
    for i, name in enumerate(NAMES):
        try:
            data = vm(name, "python3 -c 'import json,platform,pathlib;print(json.dumps({\"hostname\":platform.node(),\"kernel\":platform.release(),\"arch\":platform.machine(),\"boot_id\":pathlib.Path(\"/proc/sys/kernel/random/boot_id\").read_text().strip(),\"os\":pathlib.Path(\"/etc/os-release\").read_text()}))'")
            v = json.loads(data)
            v.update(name=name, role='controller' if i == 0 else 'agent', node=None if i == 0 else 'node' + str(i + 1), ip=ip(name), cpus=1, memory_mib=1024, disk_gib=8)
            info.append(v)
            unit = 'barecluster-controller' if i == 0 else 'barecluster-agent'
            detail = vm(name, 'sudo systemctl --no-pager status '+unit+'; sudo ss -lntp'+('' if i == 0 else '; sudo iptables -S BARECLUSTER_AGENT'))
            (EVIDENCE / (name + '-services.txt')).write_text(detail)
        except RuntimeError:
            continue
    if info:
        assert len({v['boot_id'] for v in info}) == len(info), 'VM boot IDs must be unique'
    (EVIDENCE / 'inventory.json').write_text(json.dumps(info, ensure_ascii=False, indent=2))
    return info


class Tunnel:
    def __enter__(self):
        with socket.socket() as s:
            s.bind(('127.0.0.1', 0))
            self.port = s.getsockname()[1]
        cfg = Path.home() / '.lima' / NAMES[0] / 'ssh.config'
        self.p = subprocess.Popen(['ssh', '-F', str(cfg), '-o', 'ExitOnForwardFailure=yes', '-o', 'ControlMaster=no', '-o', 'ControlPath=none', '-N',
             '-L', f'127.0.0.1:{self.port}:127.0.0.1:8080', 'lima-' + NAMES[0]], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        for _ in range(50):
            if self.p.poll() is not None:
                raise RuntimeError('SSH tunnel exited')
            try:
                with socket.create_connection(('127.0.0.1', self.port), timeout=.2):
                    break
            except OSError:
                time.sleep(.1)
        self.base = f'http://127.0.0.1:{self.port}'
        return self

    def __exit__(self, *args):
        self.p.terminate()
        self.p.wait(timeout=10)

    def api(self, path='/status', method='GET', data=None, auth=True):
        req = urllib.request.Request(self.base + path, method=method,
             data=None if data is None else json.dumps(data).encode(), headers={'Content-Type': 'application/json'})
        if auth:
            req.add_header('Authorization', 'Bearer ' + TOKEN)
        with urllib.request.urlopen(req, timeout=15) as res:
            return json.load(res)

    def wait(self, predicate, label, timeout=90):
        end = time.monotonic() + timeout
        last = None
        while time.monotonic() < end:
            try:
                last = self.api()
                if predicate(last):
                    return last
            except (OSError, ValueError):
                pass
            time.sleep(.4)
        raise RuntimeError(f'{label} timeout: {last}')


def healthy(n):
    return lambda s: s['services']['demo']['desired'] == n and s['services']['demo']['healthy'] == n


def ids(s):
    return {r['id'] for n in s['nodes'] if n['online'] for r in n['replicas']}


def test():
    # Reset only the optional third VM's availability, preserving its disk/state.
    existing = [json.loads(v) for v in run(['limactl','list','--json']).splitlines() if v.strip()]
    if any(v['name']==NAMES[2] and v['status']=='Running' for v in existing):
        run(['limactl','stop','-y',NAMES[2]])
    results = []
    started = dt.datetime.now(dt.timezone.utc).isoformat()
    def capture(label, s, note):
        file = f'{len(results)+1:02d}-{label}.json'
        (EVIDENCE/file).write_text(json.dumps(s, indent=2))
        results.append({'scenario': label, 'passed': True, 'note': note, 'evidence': file,
                        'time': dt.datetime.now(dt.timezone.utc).isoformat()})
        (EVIDENCE/'results.json').write_text(json.dumps({'started_at': started, 'results': results}, indent=2))
        emit('PASS ' + label + ': ' + note)
    with Tunnel() as t:
        t.api('/services/demo', 'PUT', {'replicas':3, 'launch': LAUNCH})
        s=t.wait(healthy(3), 'default');capture('default-start',s,'3 healthy replicas on worker vm2; vm1 is controller only')
        t.api('/services/demo/scale','POST',{'replicas':5})
        capture('scale-up',t.wait(healthy(5),'scale up'),'5 healthy replicas')
        t.api('/services/demo/scale','POST',{'replicas':2})
        s=t.wait(healthy(2),'scale down');capture('scale-down',s,'2 healthy replicas')
        start_vm(NAMES[2]);deploy(NAMES[2],3)
        t.api('/services/demo/scale','POST',{'replicas':6})
        s=t.wait(lambda s:healthy(6)(s) and len(s['nodes'])==2 and all(n['online'] and len(n['replicas'])==3 for n in s['nodes']),'new host balance')
        capture('third-vm',s,'new worker vm3 introduced; 6 replicas distributed 3+3')
        victim=next(r for n in s['nodes'] if n['id']=='node2' for r in n['replicas'])
        vm(NAMES[1],f"sudo kill -9 {victim['pid']}")
        s=t.wait(lambda s:healthy(6)(s) and victim['id'] not in ids(s),'process recovery')
        capture('workload-crash',s,'SIGKILL workload on vm2; new replica ID')
        emit('Powering OFF the entire vm2 using limactl stop --force')
        run(['limactl','stop','-y','--force',NAMES[1]])
        stopped=json.loads(run(['limactl','list','--json',NAMES[1]]))
        assert stopped['status']=='Stopped'
        (EVIDENCE/'vm2-powered-off.json').write_text(json.dumps({k:stopped[k] for k in ('name','status','vmType','arch','cpus','memory')}))
        s=t.wait(lambda s:healthy(6)(s) and any(n['id']=='node2' and not n['online'] for n in s['nodes']),'host recovery')
        capture('vm-poweroff',s,'vm2 is Stopped; replicas recovered on vm3')
        start_vm(NAMES[1])
        s=t.wait(lambda s:healthy(6)(s) and all(n['online'] and len(n['replicas'])==3 for n in s['nodes']),'node return')
        capture('vm-return',s,'vm2 restarted; agents recovered; balanced 3+3')
        seen={t.api('/proxy/demo/work?ms=1',auth=False)['replica_id'] for _ in range(18)}
        assert len(seen)==6
        try:
            t.api(auth=False);raise AssertionError('unauthorized status accepted')
        except urllib.error.HTTPError as error:
            assert error.code==401
        capture('gateway-auth',t.api(),'round robin reaches all 6 replicas; unauthorized /status is 401')
        port=next(r['port'] for n in s['nodes'] if n['id']=='node3' for r in n['replicas'])
        probe=f'''python3 - <<'CHECK'
import json,socket
result={{}}
for port in (9091,{port}):
 try:
  s=socket.create_connection(('lima-barecluster-vm3.internal',port),timeout=2);s.close();result[str(port)]='OPEN'
 except OSError:result[str(port)]='BLOCKED'
print(json.dumps(result))
CHECK'''
        network=json.loads(vm(NAMES[1],probe));assert set(network.values())=={'BLOCKED'},network
        (EVIDENCE/'network-check.json').write_text(json.dumps({'source':'vm2','destination':'vm3','ports':network},indent=2))
        capture('network-access',t.api(),'vm2 cannot reach agent vm3:9091 or workload port; controller remains authorized')
        before=ids(t.api());vm(NAMES[0],'sudo systemctl restart barecluster-controller')
        s=t.wait(lambda s:healthy(6)(s) and ids(s)==before,'controller restart')
        capture('controller-restart',s,'desired persisted and live replica IDs preserved')
        t.api('/services/demo','PUT',{'replicas':2,'launch':LAUNCH,'autoscale':{'enabled':True,'min':2,'max':6,'target_inflight':2}})
        t.wait(healthy(2),'autoscale baseline')
        end_load=threading.Event();errors=[]
        def load():
            while not end_load.is_set():
                try:t.api('/proxy/demo/work?ms=1000',auth=False)
                except OSError as e:errors.append(str(e))
        with concurrent.futures.ThreadPoolExecutor(max_workers=24) as pool:
            jobs=[pool.submit(load) for _ in range(24)]
            try:capture('autoscale-up',t.wait(healthy(6),'autoscale up'),'24 clients; replicas grew from 2 to max=6')
            finally:
                end_load.set()
                for j in jobs:j.result(timeout=20)
        assert not errors,errors[:3]
        capture('autoscale-down',t.wait(healthy(2),'autoscale down',timeout=100),'after load stopped, replicas decreased to min=2')
        t.api('/services/demo','PUT',{'replicas':3,'launch':LAUNCH})
        s=t.wait(lambda s:healthy(3)(s) and len(s['nodes'])==2 and sorted(len(n['replicas']) for n in s['nodes'])==[1,2],'final balanced state')
        capture('ready-for-demo',s,'3 VMs: dedicated controller and 2 workers; 3 healthy replicas; autoscale disabled')
    info=inventory();assert len(info)==3
    checks={}
    for name in NAMES[1:]:
        output=vm(name,"test ! -e /etc/barecluster/services.json && test ! -e /tmp/barecluster-install/config && test ! -e /var/lib/barecluster-controller/state.json && echo NO_WORKLOAD_CONFIG_FILES").strip()
        assert output=='NO_WORKLOAD_CONFIG_FILES'
        checks[name]=output
    assert vm(NAMES[0],'systemctl is-active barecluster-agent || true').strip()=='inactive'
    (EVIDENCE/'config-placement.json').write_text(json.dumps(checks,indent=2))
    emit(f'Completed {len(results)} VM scenarios; final state is ready for demonstration')


def main():
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument('action',choices=['up','test','status','stop'])
    a=parser.parse_args();EVIDENCE.mkdir(parents=True,exist_ok=True);init_token()
    if a.action=='up':
        for i,name in enumerate(NAMES[:2],1):start_vm(name);deploy(name,i)
        inventory()
    elif a.action=='test':test()
    elif a.action=='status':
        with Tunnel() as t:print(json.dumps(t.api(),indent=2))
    elif a.action=='stop':
        for name in reversed(NAMES):
            rows=[json.loads(s) for s in run(['limactl','list','--json']).splitlines() if s.strip()]
            if any(r['name']==name and r['status']=='Running' for r in rows):run(['limactl','stop','-y',name])
        emit('Stopped lab VMs; disks and configuration preserved')

if __name__=='__main__':main()

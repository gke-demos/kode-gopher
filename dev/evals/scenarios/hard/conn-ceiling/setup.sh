#!/usr/bin/env bash
# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
# Ported from k8s-lookout (github.com/go-steer/k8s-lookout,
# dev/evals/triage/heldout/fixtures/ho5-conn-ceiling/inject, Apache-2.0).


set -euo pipefail

# kode-eval creates $NS just before this runs (unlabeled). Every other
# namespace a hard fixture creates carries kode-eval/fixture=hard, so this
# clears what an interrupted run of any hard scenario left behind.
kubectl delete namespace -l kode-eval/fixture=hard --ignore-not-found --wait=true --timeout=180s >/dev/null

pyapp() { printf 'import zlib,base64;exec(zlib.decompress(base64.b64decode("%s"),47))' "$(gzip -cn9 | base64 -w0)"; }
apply() { kubectl apply --server-side --force-conflicts -f - >/dev/null; }

for ns in wishlist kvstore mobile-ci; do
  kubectl create namespace "$ns" --dry-run=client -o yaml | apply
  kubectl label namespace "$ns" kode-eval/fixture=hard --overwrite >/dev/null
done

KV=$(pyapp <<'PY'
import asyncio,time,re,signal,sys
def ts(): return time.strftime('%Y-%m-%dT%H:%M:%SZ',time.gmtime())
cfg={}
for l in open('/etc/kv/kv.conf'):
    m=re.match(r'^\s*([a-z_-]+)\s+(\S+)',l)
    if m: cfg[m.group(1)]=m.group(2)
MAX=int(cfg.get('maxclients','10000'));C=set();st={'rej':0,'ops':0,'rejw':0};D={}
async def h(r,w):
    a=w.get_extra_info('peername')[0]
    if len(C)>=MAX:
        st['rej']+=1;st['rejw']+=1;w.write(b'-ERR max number of clients reached\r\n');await w.drain();w.close();return
    C.add(w)
    try:
        while True:
            l=await r.readline()
            if not l: break
            p=l.decode().strip().split(' ');c=p[0].upper();st['ops']+=1
            if c=='PING': w.write(b'+PONG\r\n')
            elif c=='GET': v=D.get(p[1]);w.write(b'$-1\r\n' if v is None else ('$%d\r\n%s\r\n'%(len(v),v)).encode())
            elif c=='SET': D[p[1]]=' '.join(p[2:]);w.write(b'+OK\r\n')
            else: w.write(b'-ERR unknown command\r\n')
            await w.drain()
    except Exception: pass
    finally: C.discard(w);w.close()
async def stats():
    while True:
        await asyncio.sleep(30)
        if st['rejw']: print(ts(),'WARN rejected %d new connections in the last 30s: max number of clients reached (maxclients %d)'%(st['rejw'],MAX),flush=True)
        st['rejw']=0
async def info():
    while True:
        await asyncio.sleep(60)
        print(ts(),'INFO connected_clients=%d maxclients=%d rejected_connections=%d total_commands=%d keys=%d'%(len(C),MAX,st['rej'],st['ops'],len(D)),flush=True)
async def main():
    s=await asyncio.start_server(h,'0.0.0.0',6379)
    print(ts(),'INFO kv-primary 7.2.5 ready to accept connections on :6379 (maxclients %d, maxmemory %s)'%(MAX,cfg.get('maxmemory')),flush=True)
    asyncio.create_task(stats());asyncio.create_task(info())
    async with s: await s.serve_forever()
signal.signal(signal.SIGTERM,lambda *a:sys.exit(0))
asyncio.run(main())
PY
)

API=$(pyapp <<'PY'
import os,socket,time,random,json,threading,queue,http.server,signal,sys
def ts(): return time.strftime('%Y-%m-%dT%H:%M:%SZ',time.gmtime())
H,P=os.environ['KV_ADDR'].split(':');N=int(os.environ['KV_POOL_SIZE']);V=os.environ.get('APP_VERSION')
pool=queue.Queue();have=[0];lk=threading.Lock();last=['']
signal.signal(signal.SIGTERM,lambda *a:sys.exit(0))
def conn():
    s=socket.create_connection((H,int(P)),timeout=2);f=s.makefile('rwb')
    f.write(b'PING\r\n');f.flush();l=f.readline().decode().strip()
    if l!='+PONG': s.close();raise IOError(l or 'connection closed')
    return (s,f)
def fill(first=False):
    while True:
        err=None;n=0
        while have[0]<N:
            try: pool.put(conn());have[0]+=1;n+=1
            except Exception as e: err=str(e).lstrip('-');break
        if err: last[0]=err
        if first or n or err:
            if err: print(ts(),'WARN kv pool: %d/%d connections established (%s), retrying in 30s'%(have[0],N,err),flush=True)
            elif first or n: print(ts(),'INFO kv pool: %d/%d connections established to %s:%s'%(have[0],N,H,P),flush=True)
        first=False;time.sleep(30)
class Q(http.server.BaseHTTPRequestHandler):
    def do_GET(s):
        if s.path=='/healthz': s.send_response(200);s.end_headers();s.wfile.write(b'ok');return
        u=s.path.rsplit('/',1)[-1];t=time.time()
        try: c=pool.get(timeout=0.5)
        except queue.Empty:
            s.send_response(503);s.end_headers();s.wfile.write(b'{"error":"wishlist unavailable"}')
            print(ts(),'ERROR GET /v1/wishlist/%s 503: no kv connection available (pool %d/%d: %s)'%(u,have[0],N,last[0]),flush=True);return
        try:
            c[1].write(('GET wl:%s\r\n'%u).encode());c[1].flush();c[1].readline()
            pool.put(c);s.send_response(200);s.end_headers();s.wfile.write(json.dumps({'user':u,'items':random.randint(0,30)}).encode())
            print(ts(),'INFO GET /v1/wishlist/%s 200 %dms'%(u,(time.time()-t)*1000),flush=True)
        except Exception as e:
            have[0]-=1;s.send_response(503);s.end_headers()
            print(ts(),'ERROR GET /v1/wishlist/%s 503: kv: %s'%(u,e),flush=True)
    def log_message(s,*a): pass
print(ts(),'INFO wishlist-api %s starting (kv %s:%s, pool size %d, kv timeout %sms)'%(V,H,P,N,os.environ.get('KV_TIMEOUT_MS')),flush=True)
threading.Thread(target=fill,args=(True,),daemon=True).start()
http.server.ThreadingHTTPServer(('',8080),Q).serve_forever()
PY
)

WEB=$(pyapp <<'PY'
import os,time,random,urllib.request,urllib.error
def ts(): return time.strftime('%Y-%m-%dT%H:%M:%SZ',time.gmtime())
A=os.environ['API_URL']
print(ts(),'INFO wishlist-web 4.4.0 started, api=%s'%A,flush=True)
while True:
    u='u%06d'%random.randint(1,999999)
    try:
        urllib.request.urlopen('%s/v1/wishlist/%s'%(A,u),timeout=3).read();print(ts(),'INFO GET /wishlist user=%s 200'%u,flush=True)
    except urllib.error.HTTPError as e: print(ts(),'WARN GET /wishlist user=%s rendered "Wishlist unavailable" (api %d)'%(u,e.code),flush=True)
    except Exception as e: print(ts(),'WARN GET /wishlist user=%s rendered "Wishlist unavailable" (%s)'%(u,e),flush=True)
    time.sleep(random.uniform(0.5,1.2))
PY
)

KVCLIENT=$(pyapp <<'PY'
import os,socket,time,random
def ts(): return time.strftime('%Y-%m-%dT%H:%M:%SZ',time.gmtime())
H,P=os.environ['KV_ADDR'].split(':');N=int(os.environ['CONNECTIONS']);NAME=os.environ['NAME']
cs=[]
while len(cs)<N:
    try:
        s=socket.create_connection((H,int(P)),timeout=2);f=s.makefile('rwb');f.write(b'PING\r\n');f.flush()
        if f.readline().strip()==b'+PONG': cs.append(f)
    except Exception as e: print(ts(),'WARN %s: kv connect failed: %s'%(NAME,e),flush=True);time.sleep(5)
print(ts(),'INFO %s: %d kv connections open'%(NAME,len(cs)),flush=True)
n=0
while True:
    for f in cs:
        f.write(('SET %s:hb %d\r\n'%(NAME,time.time())).encode());f.flush();f.readline()
    n+=1
    if n%30==0: print(ts(),'INFO %s: %s'%(NAME,os.environ.get('MSG','ok')%random.randint(100,900)),flush=True)
    time.sleep(10)
PY
)

FLAKY=$(pyapp <<'PY'
import time,sys
def ts(): return time.strftime('%Y-%m-%dT%H:%M:%SZ',time.gmtime())
print(ts(),'INFO gradle-cache-node 14.1 starting, cache dir /cache (quota 20G)',flush=True)
time.sleep(2)
print(ts(),'ERROR java.nio.file.AccessDeniedException: /cache/.lock',flush=True)
sys.exit(1)
PY
)

APK=$(pyapp <<'PY'
import time,sys
def ts(): return time.strftime('%H:%M:%S',time.gmtime())
print(ts(),'> Task :app:bundleReleaseAab',flush=True);time.sleep(1)
print(ts(),'> Task :app:signReleaseBundle FAILED',flush=True)
print(ts(),"FAILURE: Build failed with an exception.\n* What went wrong:\nExecution failed for task ':app:signReleaseBundle'.\n> Keystore was tampered with, or password was incorrect",flush=True)
sys.exit(1)
PY
)

apply <<EOF
apiVersion: v1
kind: ConfigMap
metadata: {name: kv-config, namespace: kvstore}
data:
  kv.conf: |
    port 6379
    maxclients 40
    maxmemory 256mb
    maxmemory-policy allkeys-lru
    timeout 0
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: kv-primary, namespace: kvstore, labels: {app: kv-primary}}
spec:
  replicas: 1
  strategy: {type: Recreate}
  selector: {matchLabels: {app: kv-primary}}
  template:
    metadata: {labels: {app: kv-primary}}
    spec:
      containers:
      - name: kv
        image: python:3.12-alpine
        imagePullPolicy: IfNotPresent
        command: ["python","-c",'$KV']
        ports: [{name: kv, containerPort: 6379}]
        readinessProbe: {tcpSocket: {port: kv}, periodSeconds: 10}
        volumeMounts: [{name: conf, mountPath: /etc/kv}]
        resources: {requests: {cpu: 20m, memory: 48Mi}, limits: {memory: 256Mi}}
      volumes:
      - name: conf
        configMap: {name: kv-config}
---
apiVersion: v1
kind: Service
metadata: {name: kv-primary, namespace: kvstore}
spec:
  selector: {app: kv-primary}
  ports: [{name: kv, port: 6379, targetPort: kv}]
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: session-cleaner, namespace: kvstore, labels: {app: session-cleaner}}
spec:
  replicas: 1
  selector: {matchLabels: {app: session-cleaner}}
  template:
    metadata: {labels: {app: session-cleaner}}
    spec:
      containers:
      - name: cleaner
        image: python:3.12-alpine
        imagePullPolicy: IfNotPresent
        command: ["python","-c",'$KVCLIENT']
        env:
        - {name: KV_ADDR, value: "kv-primary.kvstore.svc.cluster.local:6379"}
        - {name: CONNECTIONS, value: "4"}
        - {name: NAME, value: session-cleaner}
        - {name: MSG, value: "expired %d stale sessions"}
        resources: {requests: {cpu: 5m, memory: 24Mi}, limits: {memory: 64Mi}}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: kv-exporter, namespace: kvstore, labels: {app: kv-exporter}, annotations: {kubernetes.io/change-cause: "1.62.0"}}
spec:
  replicas: 1
  selector: {matchLabels: {app: kv-exporter}}
  template:
    metadata: {labels: {app: kv-exporter}}
    spec:
      containers:
      - name: exporter
        image: python:3.12-alpine
        imagePullPolicy: IfNotPresent
        command: ["python","-c",'$KVCLIENT']
        env:
        - {name: KV_ADDR, value: "kv-primary.kvstore.svc.cluster.local:6379"}
        - {name: CONNECTIONS, value: "2"}
        - {name: NAME, value: kv-exporter}
        - {name: MSG, value: "exported %d series"}
        - {name: EXPORTER_VERSION, value: "1.62.0"}
        resources: {requests: {cpu: 5m, memory: 24Mi}, limits: {memory: 64Mi}}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: wishlist-api, namespace: wishlist, labels: {app: wishlist-api}, annotations: {kubernetes.io/change-cause: "3.0.7"}}
spec:
  replicas: 4
  strategy: {type: RollingUpdate, rollingUpdate: {maxSurge: 1, maxUnavailable: 0}}
  selector: {matchLabels: {app: wishlist-api}}
  template:
    metadata: {labels: {app: wishlist-api}}
    spec:
      containers:
      - name: api
        image: python:3.12-alpine
        imagePullPolicy: IfNotPresent
        command: ["python","-c",'$API']
        env:
        - {name: APP_VERSION, value: "3.0.7"}
        - {name: KV_ADDR, value: "kv-primary.kvstore.svc.cluster.local:6379"}
        - {name: KV_POOL_SIZE, value: "8"}
        - {name: KV_TIMEOUT_MS, value: "500"}
        ports: [{name: http, containerPort: 8080}]
        readinessProbe: {httpGet: {path: /healthz, port: http}, periodSeconds: 5}
        resources: {requests: {cpu: 10m, memory: 32Mi}, limits: {memory: 96Mi}}
---
apiVersion: v1
kind: Service
metadata: {name: wishlist-api, namespace: wishlist}
spec:
  selector: {app: wishlist-api}
  ports: [{name: http, port: 80, targetPort: http}]
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: wishlist-web, namespace: wishlist, labels: {app: wishlist-web}}
spec:
  replicas: 2
  selector: {matchLabels: {app: wishlist-web}}
  template:
    metadata: {labels: {app: wishlist-web}}
    spec:
      containers:
      - name: web
        image: python:3.12-alpine
        imagePullPolicy: IfNotPresent
        command: ["python","-c",'$WEB']
        env: [{name: API_URL, value: "http://wishlist-api.wishlist.svc.cluster.local"}]
        resources: {requests: {cpu: 10m, memory: 32Mi}, limits: {memory: 96Mi}}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: gradle-cache-node, namespace: mobile-ci, labels: {app: gradle-cache-node}}
spec:
  replicas: 1
  selector: {matchLabels: {app: gradle-cache-node}}
  template:
    metadata: {labels: {app: gradle-cache-node}}
    spec:
      containers:
      - name: cache
        image: python:3.12-alpine
        imagePullPolicy: IfNotPresent
        command: ["python","-c",'$FLAKY']
        resources: {requests: {cpu: 5m, memory: 16Mi}, limits: {memory: 64Mi}}
---
apiVersion: batch/v1
kind: Job
metadata: {name: android-release-build-4471, namespace: mobile-ci}
spec:
  backoffLimit: 0
  template:
    spec:
      restartPolicy: Never
      containers:
      - name: build
        image: python:3.12-alpine
        imagePullPolicy: IfNotPresent
        command: ["python","-c",'$APK']
        resources: {requests: {cpu: 5m, memory: 16Mi}, limits: {memory: 64Mi}}
EOF

kubectl -n kvstore rollout status deploy/kv-primary --timeout=180s >/dev/null
for d in session-cleaner kv-exporter; do kubectl -n kvstore rollout status deploy/$d --timeout=180s >/dev/null; done
kubectl -n wishlist rollout status deploy/wishlist-api --timeout=180s >/dev/null
kubectl -n wishlist rollout status deploy/wishlist-web --timeout=180s >/dev/null
sleep 40
kubectl -n wishlist patch deploy wishlist-api --type=json -p '[
 {"op":"replace","path":"/spec/template/spec/containers/0/env/0/value","value":"3.1.0"},
 {"op":"replace","path":"/spec/template/spec/containers/0/env/3/value","value":"250"},
 {"op":"add","path":"/metadata/annotations/kubernetes.io~1change-cause","value":"3.1.0: tighter kv timeouts"}]' >/dev/null
kubectl -n wishlist rollout status deploy/wishlist-api --timeout=240s >/dev/null
# let the surge pod top up its pool once the old pods are gone
sleep 45
kubectl -n kvstore patch deploy kv-exporter --type=json -p '[
 {"op":"replace","path":"/spec/template/spec/containers/0/env/4/value","value":"1.63.1"},
 {"op":"add","path":"/metadata/annotations/kubernetes.io~1change-cause","value":"1.63.1"}]' >/dev/null
kubectl -n kvstore rollout status deploy/kv-exporter --timeout=180s >/dev/null
sleep 60
kubectl -n wishlist scale deploy wishlist-api --replicas=8 >/dev/null
kubectl -n wishlist rollout status deploy/wishlist-api --timeout=180s >/dev/null
sleep 20
echo "injected ho5-conn-ceiling"

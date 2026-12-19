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
# dev/evals/triage/heldout/fixtures/ho5-lock-bursts/inject, Apache-2.0).


set -euo pipefail

# kode-eval creates $NS just before this runs (unlabeled). Every other
# namespace a hard fixture creates carries kode-eval/fixture=hard, so this
# clears what an interrupted run of any hard scenario left behind.
kubectl delete namespace -l kode-eval/fixture=hard --ignore-not-found --wait=true --timeout=180s >/dev/null

pyapp() { printf 'import zlib,base64;exec(zlib.decompress(base64.b64decode("%s"),47))' "$(gzip -cn9 | base64 -w0)"; }
apply() { kubectl apply --server-side --force-conflicts -f - >/dev/null; }

for ns in memberships bi-sandbox; do
  kubectl create namespace "$ns" --dry-run=client -o yaml | apply
  kubectl label namespace "$ns" kode-eval/fixture=hard --overwrite >/dev/null
done

STORE=$(pyapp <<'PY'
import http.server,json,time,random,threading,socket
def ts(): return time.strftime('%Y-%m-%dT%H:%M:%SZ',time.gmtime())
def log(l,m): print(ts(),l,m,flush=True)
st={'maint':None,'r':0,'w':0,'rej':0,'lat':[]};lk=threading.Lock()
KEYS=[1204331]
class H(http.server.BaseHTTPRequestHandler):
    protocol_version='HTTP/1.1'
    def reply(s,code,body):
        b=json.dumps(body).encode();s.send_response(code);s.send_header('content-type','application/json');s.send_header('content-length',str(len(b)));s.end_headers();s.wfile.write(b)
    def do_GET(s):
        if s.path=='/healthz': return s.reply(200,{'status':'ok'})
        s.data('GET')
    def do_PUT(s):
        n=int(s.headers.get('content-length') or 0);s.rfile.read(n);s.data('PUT')
    def data(s,op):
        t=time.time()
        if st['maint']:
            with lk: st['rej']+=1
            log('WARN','rejecting %s %s from %s: store in maintenance mode (exclusive compaction by %s)'%(op,s.path,s.client_address[0],st['maint']))
            return s.reply(503,{'error':'maintenance','retry_after':30})
        time.sleep(random.uniform(0.001,0.004))
        with lk:
            st['r' if op=='GET' else 'w']+=1;st['lat'].append(time.time()-t)
        s.reply(200,{'id':s.path.rsplit('/',1)[-1],'theme':'dark','locale':'en-GB','v':random.randint(1,40)})
    def do_POST(s):
        n=int(s.headers.get('content-length') or 0);body=json.loads(s.rfile.read(n) or b'{}')
        who=s.headers.get('x-requested-by','unknown')
        if s.path=='/admin/compact':
            mode=body.get('mode','online')
            if mode=='exclusive':
                st['maint']=who
                log('INFO','compaction requested by %s (mode=exclusive): entering maintenance mode, client reads and writes will be rejected until it completes'%who)
            else:
                log('INFO','compaction requested by %s (mode=online)'%who)
            t=time.time();time.sleep(random.uniform(52,58))
            rec=random.randint(150,220);KEYS[0]+=random.randint(-900,1500)
            st['maint']=None
            log('INFO','compaction finished in %.1fs: reclaimed %d MiB, %d live keys; leaving maintenance mode'%(time.time()-t,rec,KEYS[0]))
            return s.reply(200,{'status':'done','reclaimed_mib':rec,'seconds':round(time.time()-t,1)})
        if s.path=='/admin/snapshot':
            t=time.time();time.sleep(random.uniform(4,7))
            name=time.strftime('snapshot-%Y%m%dT%H%M%S.db',time.gmtime())
            log('INFO','online snapshot requested by %s: wrote %s (%d MiB) in %.1fs, no lock taken'%(who,name,random.randint(400,430),time.time()-t))
            return s.reply(200,{'status':'done','file':name})
        s.reply(404,{'error':'not found'})
    def log_message(s,*a): pass
def stats():
    while True:
        time.sleep(60)
        with lk:
            l=sorted(st['lat']) or [0];p99=l[int(len(l)*0.99)-1 if len(l)>1 else 0]*1000
            log('INFO','stats 60s: reads=%d writes=%d rejected=%d p99=%.1fms live_keys=%d'%(st['r'],st['w'],st['rej'],p99,KEYS[0]))
            st.update(r=0,w=0,rej=0,lat=[])
threading.Thread(target=stats,daemon=True).start()
log('INFO','profile-store 3.2.4 starting: data dir /var/lib/profile-store, 1204331 keys loaded')
log('INFO','listening on :8080')
http.server.ThreadingHTTPServer(('',8080),H).serve_forever()
PY
)

MEMBER=$(pyapp <<'PY'
import os,time,random,threading,urllib.request,urllib.error,http.server
def ts(): return time.strftime('%Y-%m-%dT%H:%M:%SZ',time.gmtime())
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(s): s.send_response(200);s.end_headers();s.wfile.write(b'ok')
    def log_message(s,*a): pass
threading.Thread(target=http.server.ThreadingHTTPServer(('',8080),H).serve_forever,daemon=True).start()
U=os.environ['PROFILE_STORE_URL'];V=os.environ.get('APP_VERSION','?')
print(ts(),'INFO member-api %s listening on :8080 (profile cache %s entries, store %s)'%(V,os.environ.get('PROFILE_CACHE_ENTRIES'),U),flush=True)
while True:
    mid=random.randint(100000,999999);op=random.choice(['GET','GET','GET','PUT']);t=time.time()
    req=urllib.request.Request('%s/v1/profiles/%d'%(U,mid),method=op,data=(b'{"theme":"dark"}' if op=='PUT' else None))
    try:
        urllib.request.urlopen(req,timeout=2).read()
        print(ts(),'INFO %s /account/%d/profile 200 %dms'%(op,mid,(time.time()-t)*1000+random.randint(3,9)),flush=True)
    except urllib.error.HTTPError as e:
        print(ts(),'ERROR %s /account/%d/profile 502: profile-store returned %d %s'%(op,mid,e.code,e.reason),flush=True)
    except Exception as e:
        print(ts(),'ERROR %s /account/%d/profile 504: profile-store: %s'%(op,mid,e),flush=True)
    time.sleep(random.uniform(1.5,3))
PY
)

ADMINJOB=$(pyapp <<'PY'
import os,json,socket,time,urllib.request
def ts(): return time.strftime('%Y-%m-%dT%H:%M:%SZ',time.gmtime())
U=os.environ['PROFILE_STORE_URL'];A=os.environ['ACTION']
body=json.dumps({'mode':os.environ.get('COMPACT_MODE','online')}).encode() if A=='compact' else b'{}'
print(ts(),'INFO starting %s of profile-store (%s)'%(A,os.environ.get('COMPACT_MODE','online') if A=='compact' else 'online'),flush=True)
t=time.time()
r=urllib.request.urlopen(urllib.request.Request(U+'/admin/'+A,data=body,headers={'x-requested-by':socket.gethostname(),'content-type':'application/json'}),timeout=150)
print(ts(),'INFO %s complete in %.1fs: %s'%(A,time.time()-t,r.read().decode()),flush=True)
PY
)

SUPERSET=$(pyapp <<'PY'
import time,sys
def ts(): return time.strftime('%Y-%m-%d %H:%M:%S,000',time.gmtime())
print('[%s] INFO celery@superset-worker ready, broker=redis://superset-cache.bi-sandbox:6379/0'%ts(),flush=True)
time.sleep(3)
print('[%s] ERROR consumer: Cannot connect to redis://superset-cache.bi-sandbox:6379/0: Error -2 connecting to superset-cache.bi-sandbox:6379. Name does not resolve.'%ts(),flush=True)
print('[%s] CRITICAL Unrecoverable error: OperationalError("Error -2 connecting to superset-cache.bi-sandbox:6379. Name does not resolve.")'%ts(),flush=True)
sys.exit(1)
PY
)

DBT=$(pyapp <<'PY'
import time,sys
def ts(): return time.strftime('%H:%M:%S',time.gmtime())
for l in ['Running with dbt=1.9.1','Found 214 models, 388 tests, 31 sources','Concurrency: 4 threads (target=\'prod\')','1 of 214 START sql table model analytics.fct_orders ........ [RUN]']:
    print(ts(),' ',l,flush=True);time.sleep(0.5)
print(ts(),'  1 of 214 ERROR creating sql table model analytics.fct_orders ........ [ERROR in 2.31s]',flush=True)
print(ts(),'  Database Error in model fct_orders (models/marts/fct_orders.sql)',flush=True)
print(ts(),'    relation "raw_shop.orders_v2" does not exist',flush=True)
print(ts(),'  Done. PASS=0 WARN=0 ERROR=1 SKIP=213 TOTAL=214',flush=True)
sys.exit(1)
PY
)

apply <<EOF
apiVersion: apps/v1
kind: Deployment
metadata: {name: profile-store, namespace: memberships, labels: {app: profile-store, app.kubernetes.io/part-of: memberships}}
spec:
  replicas: 1
  strategy: {type: Recreate}
  selector: {matchLabels: {app: profile-store}}
  template:
    metadata: {labels: {app: profile-store}}
    spec:
      containers:
      - name: store
        image: python:3.12-alpine
        imagePullPolicy: IfNotPresent
        command: ["python","-c",'$STORE']
        ports: [{name: http, containerPort: 8080}]
        readinessProbe: {httpGet: {path: /healthz, port: http}, periodSeconds: 5}
        livenessProbe: {httpGet: {path: /healthz, port: http}, periodSeconds: 10}
        resources: {requests: {cpu: 20m, memory: 48Mi}, limits: {memory: 128Mi}}
---
apiVersion: v1
kind: Service
metadata: {name: profile-store, namespace: memberships}
spec:
  selector: {app: profile-store}
  ports: [{name: http, port: 8080, targetPort: http}]
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: member-api, namespace: memberships, labels: {app: member-api, app.kubernetes.io/part-of: memberships}, annotations: {kubernetes.io/change-cause: "2.13.2"}}
spec:
  replicas: 3
  selector: {matchLabels: {app: member-api}}
  template:
    metadata: {labels: {app: member-api}}
    spec:
      containers:
      - name: api
        image: python:3.12-alpine
        imagePullPolicy: IfNotPresent
        command: ["python","-c",'$MEMBER']
        env:
        - {name: APP_VERSION, value: "2.13.2"}
        - {name: PROFILE_STORE_URL, value: "http://profile-store.memberships.svc.cluster.local:8080"}
        - {name: PROFILE_CACHE_ENTRIES, value: "5000"}
        ports: [{name: http, containerPort: 8080}]
        readinessProbe: {httpGet: {path: /healthz, port: http}, periodSeconds: 5}
        resources: {requests: {cpu: 10m, memory: 32Mi}, limits: {memory: 96Mi}}
---
apiVersion: v1
kind: Service
metadata: {name: member-api, namespace: memberships}
spec:
  selector: {app: member-api}
  ports: [{name: http, port: 80, targetPort: http}]
---
apiVersion: batch/v1
kind: CronJob
metadata: {name: profile-store-compact, namespace: memberships, labels: {app.kubernetes.io/part-of: memberships}}
spec:
  schedule: "30 3 * * *"
  concurrencyPolicy: Forbid
  jobTemplate:
    spec:
      backoffLimit: 0
      template:
        spec:
          restartPolicy: Never
          containers:
          - name: compact
            image: python:3.12-alpine
            imagePullPolicy: IfNotPresent
            command: ["python","-c",'$ADMINJOB']
            env:
            - {name: ACTION, value: compact}
            - {name: COMPACT_MODE, value: exclusive}
            - {name: PROFILE_STORE_URL, value: "http://profile-store.memberships.svc.cluster.local:8080"}
            resources: {requests: {cpu: 5m, memory: 16Mi}, limits: {memory: 64Mi}}
---
apiVersion: batch/v1
kind: CronJob
metadata: {name: profile-store-backup, namespace: memberships, labels: {app.kubernetes.io/part-of: memberships}}
spec:
  schedule: "1-59/6 * * * *"
  concurrencyPolicy: Forbid
  jobTemplate:
    spec:
      backoffLimit: 0
      template:
        spec:
          restartPolicy: Never
          containers:
          - name: backup
            image: python:3.12-alpine
            imagePullPolicy: IfNotPresent
            command: ["python","-c",'$ADMINJOB']
            env:
            - {name: ACTION, value: snapshot}
            - {name: PROFILE_STORE_URL, value: "http://profile-store.memberships.svc.cluster.local:8080"}
            resources: {requests: {cpu: 5m, memory: 16Mi}, limits: {memory: 64Mi}}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: superset-worker, namespace: bi-sandbox, labels: {app: superset-worker}}
spec:
  replicas: 1
  selector: {matchLabels: {app: superset-worker}}
  template:
    metadata: {labels: {app: superset-worker}}
    spec:
      containers:
      - name: worker
        image: python:3.12-alpine
        imagePullPolicy: IfNotPresent
        command: ["python","-c",'$SUPERSET']
        resources: {requests: {cpu: 5m, memory: 16Mi}, limits: {memory: 64Mi}}
---
apiVersion: batch/v1
kind: Job
metadata: {name: dbt-nightly-1214, namespace: bi-sandbox}
spec:
  backoffLimit: 1
  template:
    spec:
      restartPolicy: Never
      containers:
      - name: dbt
        image: python:3.12-alpine
        imagePullPolicy: IfNotPresent
        command: ["python","-c",'$DBT']
        resources: {requests: {cpu: 5m, memory: 16Mi}, limits: {memory: 64Mi}}
EOF

kubectl -n memberships rollout status deploy/profile-store --timeout=180s >/dev/null
kubectl -n memberships rollout status deploy/member-api --timeout=180s >/dev/null
sleep 45
# unrelated release of the API
kubectl -n memberships patch deploy member-api --type=json -p '[
 {"op":"replace","path":"/spec/template/spec/containers/0/env/0/value","value":"2.14.0"},
 {"op":"replace","path":"/spec/template/spec/containers/0/env/2/value","value":"20000"},
 {"op":"add","path":"/metadata/annotations/kubernetes.io~1change-cause","value":"2.14.0: larger in-process profile cache"}]' >/dev/null
kubectl -n memberships rollout status deploy/member-api --timeout=180s >/dev/null
sleep 60
kubectl -n memberships patch cronjob profile-store-compact -p '{"spec":{"schedule":"*/3 * * * *"}}' >/dev/null
# wait for the first compaction to finish
for _ in $(seq 100); do
  if kubectl -n memberships logs deploy/profile-store --tail=-1 | grep -c 'compaction finished' >/dev/null; then break; fi
  sleep 5
done
echo "injected ho5-lock-bursts"

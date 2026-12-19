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
# dev/evals/triage/heldout/fixtures/ho5-export-two/inject, Apache-2.0).


set -euo pipefail

# kode-eval creates $NS just before this runs (unlabeled). Every other
# namespace a hard fixture creates carries kode-eval/fixture=hard, so this
# clears what an interrupted run of any hard scenario left behind.
kubectl delete namespace -l kode-eval/fixture=hard --ignore-not-found --wait=true --timeout=180s >/dev/null

pyapp() { printf 'import zlib,base64;exec(zlib.decompress(base64.b64decode("%s"),47))' "$(gzip -cn9 | base64 -w0)"; }
apply() { kubectl apply --server-side --force-conflicts -f - >/dev/null; }

for ns in account-export objstore sales-tools; do
  kubectl create namespace "$ns" --dry-run=client -o yaml | apply
  kubectl label namespace "$ns" kode-eval/fixture=hard --overwrite >/dev/null
done

EXPAPI=$(pyapp <<'PY'
import http.server,json,time,threading,collections,os,signal,sys
def ts(): return time.strftime('%Y-%m-%dT%H:%M:%SZ',time.gmtime())
Q=collections.deque();lk=threading.Lock();st={'done':0,'failed':0};V=os.environ.get('APP_VERSION')
signal.signal(signal.SIGTERM,lambda *a:sys.exit(0))
def fmt(s): return '%dm%02ds'%(s//60,s%60)
def stats():
    while True:
        time.sleep(60)
        with lk:
            old=fmt(time.time()-Q[0][1]) if Q else '0m00s'
            print(ts(),'INFO export queue: pending=%d oldest_wait=%s completed_1m=%d failed_1m=%d'%(len(Q),old,st['done'],st['failed']),flush=True);st.update(done=0,failed=0)
class H(http.server.BaseHTTPRequestHandler):
    def j(s,c,b):
        b=json.dumps(b).encode();s.send_response(c);s.send_header('content-length',str(len(b)));s.end_headers();s.wfile.write(b)
    def do_GET(s):
        if s.path=='/healthz': return s.j(200,{'ok':True})
        if s.path.startswith('/v1/exports/next'):
            with lk: job=Q.popleft() if Q else None
            if not job: return s.j(204,{})
            return s.j(200,{'id':job[0],'account':job[2],'queued_seconds':int(time.time()-job[1])})
        s.j(404,{})
    def do_POST(s):
        n=int(s.headers.get('content-length') or 0);b=json.loads(s.rfile.read(n) or b'{}')
        if s.path=='/v1/exports':
            eid='exp-%s'%os.urandom(4).hex()
            with lk: Q.append((eid,time.time(),b['account']))
            print(ts(),'INFO accepted export %s for account %s (position %d)'%(eid,b['account'],len(Q)),flush=True);return s.j(202,{'id':eid})
        if s.path.endswith('/complete'):
            eid=s.path.split('/')[3]
            with lk: st['done' if b['status']=='ready' else 'failed']+=1
            if b['status']=='ready': print(ts(),'INFO export %s ready (%s)'%(eid,b.get('size')),flush=True)
            else: print(ts(),'WARN export %s failed: %s'%(eid,b.get('error')),flush=True)
            return s.j(200,{})
        s.j(404,{})
    def log_message(s,*a): pass
threading.Thread(target=stats,daemon=True).start()
print(ts(),'INFO export-api %s listening on :8080'%V,flush=True)
http.server.ThreadingHTTPServer(('',8080),H).serve_forever()
PY
)

WORKER=$(pyapp <<'PY'
import os,json,time,random,signal,sys,urllib.request,urllib.error
def ts(): return time.strftime('%Y-%m-%dT%H:%M:%SZ',time.gmtime())
A=os.environ['EXPORT_API'];B=os.environ['BLOB_URL']
signal.signal(signal.SIGTERM,lambda *a:sys.exit(0))
def post(u,b,h={}): return urllib.request.urlopen(urllib.request.Request(u,data=json.dumps(b).encode(),headers=dict({'content-type':'application/json'},**h)),timeout=10)
print(ts(),'INFO export-worker 1.9.2 polling %s'%A,flush=True)
while True:
    try: r=urllib.request.urlopen(A+'/v1/exports/next',timeout=5)
    except Exception as e: print(ts(),'WARN poll failed: %s'%e,flush=True);time.sleep(5);continue
    if r.status==204: time.sleep(3);continue
    j=json.loads(r.read());eid=j['id']
    print(ts(),'INFO building archive for %s (account %s, waited %ds)'%(eid,j['account'],j['queued_seconds']),flush=True)
    time.sleep(random.uniform(11,16))
    mb=round(random.uniform(31,95),1) if random.random()<0.4 else round(random.uniform(1.5,18),1)
    key='exports/%s/%s.zip'%(time.strftime('%Y/%m/%d',time.gmtime()),eid)
    print(ts(),'INFO archive built for %s: %.1f MB, uploading to %s'%(eid,mb,key),flush=True)
    try:
        post(B+'/v1/objects',{'key':key,'size_bytes':int(mb*1048576)},{'x-client':'export-worker'}).read()
        post(A+'/v1/exports/%s/complete'%eid,{'status':'ready','size':'%.1f MB'%mb}).read()
        print(ts(),'INFO export %s uploaded'%eid,flush=True)
    except urllib.error.HTTPError as e:
        print(ts(),'ERROR export %s: upload failed: %d %s'%(eid,e.code,e.reason),flush=True)
        post(A+'/v1/exports/%s/complete'%eid,{'status':'failed','error':'upload failed (%d)'%e.code}).read()
PY
)

BLOB=$(pyapp <<'PY'
import os,json,time,http.server,signal,sys
def ts(): return time.strftime('%Y-%m-%dT%H:%M:%SZ',time.gmtime())
M=int(os.environ.get('MAX_OBJECT_MB','0'));V=os.environ.get('APP_VERSION')
signal.signal(signal.SIGTERM,lambda *a:sys.exit(0))
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(s): s.send_response(200);s.end_headers();s.wfile.write(b'ok')
    def do_POST(s):
        n=int(s.headers.get('content-length') or 0);b=json.loads(s.rfile.read(n));mb=b['size_bytes']/1048576
        if M and mb>M:
            print(ts(),'WARN PUT %s 413 client=%s: object size %.1f MiB exceeds max_object_size %d MiB'%(b['key'],s.headers.get('x-client'),mb,M),flush=True)
            s.send_response(413);s.end_headers();return
        print(ts(),'INFO PUT %s 201 client=%s size=%.1fMiB storage_class=STANDARD'%(b['key'],s.headers.get('x-client'),mb),flush=True)
        s.send_response(201);s.end_headers()
    def log_message(s,*a): pass
print(ts(),'INFO blob-gateway %s listening on :8080 (bucket acme-customer-exports, max_object_size %s)'%(V,('%d MiB'%M) if M else 'unlimited'),flush=True)
http.server.ThreadingHTTPServer(('',8080),H).serve_forever()
PY
)

PORTAL=$(pyapp <<'PY'
import os,json,time,random,urllib.request
def ts(): return time.strftime('%Y-%m-%dT%H:%M:%SZ',time.gmtime())
A=os.environ['EXPORT_API']
print(ts(),'INFO privacy-portal 2.2.0 started',flush=True)
while True:
    acc='AC-%07d'%random.randint(0,9999999)
    try:
        r=json.loads(urllib.request.urlopen(urllib.request.Request(A+'/v1/exports',data=json.dumps({'account':acc}).encode(),headers={'content-type':'application/json'}),timeout=5).read())
        print(ts(),'INFO data export requested by %s -> %s'%(acc,r['id']),flush=True)
    except Exception as e: print(ts(),'ERROR data export request for %s failed: %s'%(acc,e),flush=True)
    time.sleep(random.uniform(3,5))
PY
)

CRM=$(pyapp <<'PY'
import time,sys
def ts(): return time.strftime('%Y-%m-%dT%H:%M:%SZ',time.gmtime())
print(ts(),'INFO lead-enricher 3.1.0 starting, provider=clearbit-proxy',flush=True)
time.sleep(3)
print(ts(),'ERROR provider returned 402 Payment Required: monthly enrichment quota exhausted for org acme-sales',flush=True)
sys.exit(3)
PY
)

IDLE=$(pyapp <<'PY'
import time
while True: time.sleep(3600)
PY
)

apply <<EOF
apiVersion: apps/v1
kind: Deployment
metadata: {name: blob-gateway, namespace: objstore, labels: {app: blob-gateway}, annotations: {kubernetes.io/change-cause: "4.0.3"}}
spec:
  replicas: 1
  selector: {matchLabels: {app: blob-gateway}}
  template:
    metadata: {labels: {app: blob-gateway}}
    spec:
      containers:
      - name: gateway
        image: python:3.12-alpine
        imagePullPolicy: IfNotPresent
        command: ["python","-c",'$BLOB']
        env:
        - {name: APP_VERSION, value: "4.0.3"}
        ports: [{name: http, containerPort: 8080}]
        readinessProbe: {httpGet: {path: /healthz, port: http}, periodSeconds: 5}
        resources: {requests: {cpu: 10m, memory: 32Mi}, limits: {memory: 96Mi}}
---
apiVersion: v1
kind: Service
metadata: {name: blob-gateway, namespace: objstore}
spec:
  selector: {app: blob-gateway}
  ports: [{name: http, port: 80, targetPort: http}]
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: export-api, namespace: account-export, labels: {app: export-api}, annotations: {kubernetes.io/change-cause: "3.1.4"}}
spec:
  replicas: 1
  strategy: {type: Recreate}
  selector: {matchLabels: {app: export-api}}
  template:
    metadata: {labels: {app: export-api}}
    spec:
      containers:
      - name: api
        image: python:3.12-alpine
        imagePullPolicy: IfNotPresent
        command: ["python","-c",'$EXPAPI']
        env:
        - {name: APP_VERSION, value: "3.1.4"}
        - {name: DEDUP_WINDOW, value: "0s"}
        ports: [{name: http, containerPort: 8080}]
        readinessProbe: {httpGet: {path: /healthz, port: http}, periodSeconds: 5}
        resources: {requests: {cpu: 10m, memory: 32Mi}, limits: {memory: 96Mi}}
---
apiVersion: v1
kind: Service
metadata: {name: export-api, namespace: account-export}
spec:
  selector: {app: export-api}
  ports: [{name: http, port: 80, targetPort: http}]
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: export-worker, namespace: account-export, labels: {app: export-worker}}
spec:
  replicas: 4
  selector: {matchLabels: {app: export-worker}}
  template:
    metadata: {labels: {app: export-worker}}
    spec:
      containers:
      - name: worker
        image: python:3.12-alpine
        imagePullPolicy: IfNotPresent
        command: ["python","-c",'$WORKER']
        env:
        - {name: EXPORT_API, value: "http://export-api.account-export.svc.cluster.local"}
        - {name: BLOB_URL, value: "http://blob-gateway.objstore.svc.cluster.local"}
        resources: {requests: {cpu: 10m, memory: 32Mi}, limits: {memory: 96Mi}}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: privacy-portal, namespace: account-export, labels: {app: privacy-portal}}
spec:
  replicas: 1
  selector: {matchLabels: {app: privacy-portal}}
  template:
    metadata: {labels: {app: privacy-portal}}
    spec:
      containers:
      - name: portal
        image: python:3.12-alpine
        imagePullPolicy: IfNotPresent
        command: ["python","-c",'$PORTAL']
        env: [{name: EXPORT_API, value: "http://export-api.account-export.svc.cluster.local"}]
        resources: {requests: {cpu: 5m, memory: 24Mi}, limits: {memory: 64Mi}}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: lead-enricher, namespace: sales-tools, labels: {app: lead-enricher}}
spec:
  replicas: 1
  selector: {matchLabels: {app: lead-enricher}}
  template:
    metadata: {labels: {app: lead-enricher}}
    spec:
      containers:
      - name: enricher
        image: python:3.12-alpine
        imagePullPolicy: IfNotPresent
        command: ["python","-c",'$CRM']
        resources: {requests: {cpu: 5m, memory: 16Mi}, limits: {memory: 64Mi}}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: quote-builder, namespace: sales-tools, labels: {app: quote-builder}}
spec:
  replicas: 1
  strategy: {type: RollingUpdate, rollingUpdate: {maxSurge: 1, maxUnavailable: 0}}
  selector: {matchLabels: {app: quote-builder}}
  template:
    metadata: {labels: {app: quote-builder}}
    spec:
      containers:
      - name: builder
        image: python:3.12-alpine
        imagePullPolicy: IfNotPresent
        command: ["python","-c",'$IDLE']
        resources: {requests: {cpu: 5m, memory: 16Mi}, limits: {memory: 64Mi}}
EOF

kubectl -n objstore rollout status deploy/blob-gateway --timeout=180s >/dev/null
for d in export-api export-worker privacy-portal; do kubectl -n account-export rollout status deploy/$d --timeout=180s >/dev/null; done
kubectl -n sales-tools rollout status deploy/quote-builder --timeout=180s >/dev/null
kubectl -n sales-tools set image deploy/quote-builder builder=ghcr.io/acme-sales/quote-builder:v2.0.0-rc1 >/dev/null
sleep 30
kubectl -n account-export patch deploy export-api --type=json -p '[
 {"op":"replace","path":"/spec/template/spec/containers/0/env/0/value","value":"3.2.0"},
 {"op":"replace","path":"/spec/template/spec/containers/0/env/1/value","value":"10m"},
 {"op":"add","path":"/metadata/annotations/kubernetes.io~1change-cause","value":"3.2.0: de-duplicate repeated export requests"}]' >/dev/null
kubectl -n account-export rollout status deploy/export-api --timeout=180s >/dev/null
sleep 75
kubectl -n objstore patch deploy blob-gateway --type=json -p '[
 {"op":"replace","path":"/spec/template/spec/containers/0/env/0/value","value":"4.1.0"},
 {"op":"add","path":"/spec/template/spec/containers/0/env/-","value":{"name":"MAX_OBJECT_MB","value":"25"}},
 {"op":"add","path":"/metadata/annotations/kubernetes.io~1change-cause","value":"4.1.0: per-object size cap (STOR-77)"}]' >/dev/null
kubectl -n objstore rollout status deploy/blob-gateway --timeout=180s >/dev/null
sleep 90
kubectl -n account-export scale deploy export-worker --replicas=1 >/dev/null
sleep 60
echo "injected ho5-export-two"

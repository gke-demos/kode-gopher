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
# dev/evals/triage/heldout/fixtures/ho5-stuck-fallback/inject, Apache-2.0).


set -euo pipefail

# kode-eval creates $NS just before this runs (unlabeled). Every other
# namespace a hard fixture creates carries kode-eval/fixture=hard, so this
# clears what an interrupted run of any hard scenario left behind.
kubectl delete namespace -l kode-eval/fixture=hard --ignore-not-found --wait=true --timeout=180s >/dev/null

pyapp() { printf 'import zlib,base64;exec(zlib.decompress(base64.b64decode("%s"),47))' "$(gzip -cn9 | base64 -w0)"; }
apply() { kubectl apply --server-side --force-conflicts -f - >/dev/null; }

for ns in personalize segments landing infra-canary; do
  kubectl create namespace "$ns" --dry-run=client -o yaml | apply
  kubectl label namespace "$ns" kode-eval/fixture=hard --overwrite >/dev/null
done

SEGSTORE=$(pyapp <<'PY'
import http.server,json,time,random,os,signal,sys
def ts(): return time.strftime('%Y-%m-%dT%H:%M:%SZ',time.gmtime())
V=os.environ.get('APP_VERSION');W=float(os.environ.get('WARMUP_SECONDS','2'))
signal.signal(signal.SIGTERM,lambda *a:(print(ts(),'INFO shutting down',flush=True),sys.exit(0)))
print(ts(),'INFO segment-store %s starting: loading segment definitions and user bitmaps'%V,flush=True)
time.sleep(W)
print(ts(),'INFO loaded 214 segment definitions (version 2026-12-15.3), 18.2M user bitmaps',flush=True)
S=['frequent-buyer','outdoor','new-parent','premium','bargain-hunter','pet-owner','gamer','home-office','runner','foodie']
class H(http.server.BaseHTTPRequestHandler):
    def j(s,b):
        b=json.dumps(b).encode();s.send_response(200);s.send_header('content-length',str(len(b)));s.end_headers();s.wfile.write(b)
    def do_GET(s):
        if s.path=='/healthz': return s.j({'ok':True})
        if s.path.startswith('/v1/segments/definitions'):
            print(ts(),'INFO served segment definitions (214) to %s'%s.client_address[0],flush=True);return s.j({'version':'2026-12-15.3','count':214})
        s.j({'segments':random.sample(S,random.randint(1,4))})
    def log_message(s,*a): pass
print(ts(),'INFO segment-store ready on :8080',flush=True)
http.server.ThreadingHTTPServer(('',8080),H).serve_forever()
PY
)

OFFERS=$(pyapp <<'PY'
import os,json,time,random,signal,sys,threading,urllib.request,http.server
def ts(): return time.strftime('%Y-%m-%dT%H:%M:%SZ',time.gmtime())
S=os.environ['SEGMENT_STORE_URL'];V=os.environ.get('APP_VERSION');D=None
signal.signal(signal.SIGTERM,lambda *a:(print(ts(),'INFO draining, bye',flush=True),sys.exit(0)))
print(ts(),'INFO offers-api %s starting (ranking %s)'%(V,os.environ.get('RANKING_WEIGHTS')),flush=True)
try:
    D=json.loads(urllib.request.urlopen(S+'/v1/segments/definitions',timeout=3).read())
    print(ts(),'INFO loaded %d segment definitions (version %s)'%(D['count'],D['version']),flush=True)
except Exception as e:
    print(ts(),'WARN could not load segment definitions from %s: %s'%(S,e),flush=True)
    print(ts(),'WARN starting in fallback mode: serving default offers',flush=True)
class H(http.server.BaseHTTPRequestHandler):
    def j(s,b):
        b=json.dumps(b).encode();s.send_response(200);s.send_header('content-length',str(len(b)));s.end_headers();s.wfile.write(b)
    def do_GET(s):
        if s.path=='/healthz': return s.j({'ok':True})
        u=s.path.split('user=')[-1]
        if D is None:
            print(ts(),'INFO GET /v1/offers user=%s 200 offers=6 source=default'%u,flush=True)
            return s.j({'source':'default','offers':['top-deal-%d'%i for i in range(6)]})
        try:
            seg=json.loads(urllib.request.urlopen('%s/v1/users/%s/segments'%(S,u),timeout=2).read())['segments']
            print(ts(),'INFO GET /v1/offers user=%s 200 offers=6 source=personalized segments=%s'%(u,','.join(seg)),flush=True)
            s.j({'source':'personalized','offers':['%s-%d'%(seg[0],i) for i in range(6)]})
        except Exception as e:
            print(ts(),'WARN GET /v1/offers user=%s 200 offers=6 source=default: segment lookup failed: %s'%(u,e),flush=True)
            s.j({'source':'default','offers':['top-deal-%d'%i for i in range(6)]})
    def log_message(s,*a): pass
print(ts(),'INFO listening on :8080',flush=True)
http.server.ThreadingHTTPServer(('',8080),H).serve_forever()
PY
)

BFF=$(pyapp <<'PY'
import os,json,time,random,urllib.request
def ts(): return time.strftime('%Y-%m-%dT%H:%M:%SZ',time.gmtime())
O=os.environ['OFFERS_URL']
print(ts(),'INFO landing-bff 9.4.1 started, offers=%s'%O,flush=True)
while True:
    u='u%07d'%random.randint(1,9999999)
    try:
        r=json.loads(urllib.request.urlopen('%s/v1/offers?user=%s'%(O,u),timeout=3).read())
        if r['source']=='personalized': print(ts(),'INFO rendered landing for %s: personalized offers'%u,flush=True)
        else: print(ts(),'INFO rendered landing for %s: "Top deals" block (no personalized offers returned)'%u,flush=True)
    except Exception as e:
        print(ts(),'ERROR landing for %s: offers-api: %s'%(u,e),flush=True)
    time.sleep(random.uniform(0.7,1.5))
PY
)

CANARY=$(pyapp <<'PY'
import time,sys
def ts(): return time.strftime('%Y-%m-%dT%H:%M:%SZ',time.gmtime())
print(ts(),'level=info msg="blackbox-canary starting" config=/etc/canary/targets.yml',flush=True)
print(ts(),'level=error msg="error loading config" err="open /etc/canary/targets.yml: no such file or directory"',flush=True)
sys.exit(1)
PY
)

ROTATE=$(pyapp <<'PY'
import time,sys
def ts(): return time.strftime('%Y-%m-%dT%H:%M:%SZ',time.gmtime())
print(ts(),'INFO cert rotation dry-run for *.internal.acme.example (12 certificates)',flush=True)
time.sleep(2)
print(ts(),'ERROR issuer acme-internal-ca: 403 PERMISSION_DENIED: caller does not have privatesca.certificates.create on pool infra-canary-pool',flush=True)
sys.exit(1)
PY
)

apply <<EOF
apiVersion: apps/v1
kind: Deployment
metadata: {name: segment-store, namespace: segments, labels: {app: segment-store}, annotations: {kubernetes.io/change-cause: "3.3.0"}}
spec:
  replicas: 1
  strategy: {type: Recreate}
  selector: {matchLabels: {app: segment-store}}
  template:
    metadata: {labels: {app: segment-store}}
    spec:
      containers:
      - name: store
        image: python:3.12-alpine
        imagePullPolicy: IfNotPresent
        command: ["python","-c",'$SEGSTORE']
        env:
        - {name: APP_VERSION, value: "3.3.0"}
        - {name: WARMUP_SECONDS, value: "2"}
        ports: [{name: http, containerPort: 8080}]
        readinessProbe: {httpGet: {path: /healthz, port: http}, periodSeconds: 5}
        resources: {requests: {cpu: 20m, memory: 48Mi}, limits: {memory: 128Mi}}
---
apiVersion: v1
kind: Service
metadata: {name: segment-store, namespace: segments}
spec:
  selector: {app: segment-store}
  ports: [{name: http, port: 80, targetPort: http}]
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: offers-api, namespace: personalize, labels: {app: offers-api}, annotations: {kubernetes.io/change-cause: "2.3.2"}}
spec:
  replicas: 4
  selector: {matchLabels: {app: offers-api}}
  template:
    metadata: {labels: {app: offers-api}}
    spec:
      containers:
      - name: api
        image: python:3.12-alpine
        imagePullPolicy: IfNotPresent
        command: ["python","-c",'$OFFERS']
        env:
        - {name: APP_VERSION, value: "2.3.2"}
        - {name: SEGMENT_STORE_URL, value: "http://segment-store.segments.svc.cluster.local"}
        - {name: RANKING_WEIGHTS, value: "ctr=0.6,margin=0.4"}
        ports: [{name: http, containerPort: 8080}]
        readinessProbe: {httpGet: {path: /healthz, port: http}, periodSeconds: 5}
        resources: {requests: {cpu: 10m, memory: 32Mi}, limits: {memory: 96Mi}}
---
apiVersion: v1
kind: Service
metadata: {name: offers-api, namespace: personalize}
spec:
  selector: {app: offers-api}
  ports: [{name: http, port: 80, targetPort: http}]
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: landing-bff, namespace: landing, labels: {app: landing-bff}}
spec:
  replicas: 2
  selector: {matchLabels: {app: landing-bff}}
  template:
    metadata: {labels: {app: landing-bff}}
    spec:
      containers:
      - name: bff
        image: python:3.12-alpine
        imagePullPolicy: IfNotPresent
        command: ["python","-c",'$BFF']
        env: [{name: OFFERS_URL, value: "http://offers-api.personalize.svc.cluster.local"}]
        resources: {requests: {cpu: 10m, memory: 32Mi}, limits: {memory: 96Mi}}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: blackbox-canary, namespace: infra-canary, labels: {app: blackbox-canary}}
spec:
  replicas: 1
  selector: {matchLabels: {app: blackbox-canary}}
  template:
    metadata: {labels: {app: blackbox-canary}}
    spec:
      containers:
      - name: canary
        image: python:3.12-alpine
        imagePullPolicy: IfNotPresent
        command: ["python","-c",'$CANARY']
        resources: {requests: {cpu: 5m, memory: 16Mi}, limits: {memory: 64Mi}}
---
apiVersion: batch/v1
kind: Job
metadata: {name: cert-rotation-dryrun-1214, namespace: infra-canary}
spec:
  backoffLimit: 0
  template:
    spec:
      restartPolicy: Never
      containers:
      - name: rotate
        image: python:3.12-alpine
        imagePullPolicy: IfNotPresent
        command: ["python","-c",'$ROTATE']
        resources: {requests: {cpu: 5m, memory: 16Mi}, limits: {memory: 64Mi}}
EOF

kubectl -n segments rollout status deploy/segment-store --timeout=180s >/dev/null
kubectl -n personalize rollout status deploy/offers-api --timeout=180s >/dev/null
kubectl -n landing rollout status deploy/landing-bff --timeout=180s >/dev/null
sleep 40
kubectl -n personalize patch deploy offers-api --type=json -p '[
 {"op":"replace","path":"/spec/template/spec/containers/0/env/0/value","value":"2.4.0"},
 {"op":"replace","path":"/spec/template/spec/containers/0/env/2/value","value":"ctr=0.5,margin=0.3,novelty=0.2"},
 {"op":"add","path":"/metadata/annotations/kubernetes.io~1change-cause","value":"2.4.0: novelty term in offer ranking"}]' >/dev/null
kubectl -n personalize rollout status deploy/offers-api --timeout=180s >/dev/null
sleep 60
# segment-store maintenance release; it takes a while to load its bitmaps
kubectl -n segments patch deploy segment-store --type=json -p '[
 {"op":"replace","path":"/spec/template/spec/containers/0/env/0/value","value":"3.3.1"},
 {"op":"replace","path":"/spec/template/spec/containers/0/env/1/value","value":"45"},
 {"op":"add","path":"/metadata/annotations/kubernetes.io~1change-cause","value":"3.3.1: bitmap compression"}]' >/dev/null
for _ in $(seq 60); do
  [[ -z "$(kubectl -n segments get endpointslices -l kubernetes.io/service-name=segment-store -o jsonpath='{.items[*].endpoints[?(@.conditions.ready==true)].addresses[0]}')" ]] && break
  sleep 1
done
sleep 5
kubectl -n personalize scale deploy offers-api --replicas=5 >/dev/null
kubectl -n personalize rollout status deploy/offers-api --timeout=180s >/dev/null
kubectl -n segments rollout status deploy/segment-store --timeout=240s >/dev/null
echo "injected ho5-stuck-fallback"

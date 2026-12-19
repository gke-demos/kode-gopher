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
# dev/evals/triage/heldout/fixtures/ho5-cpu-default/inject, Apache-2.0).


set -euo pipefail

# kode-eval creates $NS just before this runs (unlabeled). Every other
# namespace a hard fixture creates carries kode-eval/fixture=hard, so this
# clears what an interrupted run of any hard scenario left behind.
kubectl delete namespace -l kode-eval/fixture=hard --ignore-not-found --wait=true --timeout=180s >/dev/null

pyapp() { printf 'import zlib,base64;exec(zlib.decompress(base64.b64decode("%s"),47))' "$(gzip -cn9 | base64 -w0)"; }
apply() { kubectl apply --server-side --force-conflicts -f - >/dev/null; }

for ns in pricing buy-flow etl-legacy; do
  kubectl create namespace "$ns" --dry-run=client -o yaml | apply
  kubectl label namespace "$ns" kode-eval/fixture=hard --overwrite >/dev/null
done

PRICING=$(pyapp <<'PY'
import os,time,json,hashlib,random,threading,urllib.request,http.server
def ts(): return time.strftime('%Y-%m-%dT%H:%M:%SZ',time.gmtime())
J=os.environ.get('LOG_FORMAT')=='json';V=os.environ.get('APP_VERSION','?')
def log(lv,msg,**kw):
    if J: print(json.dumps(dict(ts=ts(),level=lv.lower(),msg=msg,**kw)),flush=True)
    else: print(ts(),lv,msg,' '.join('%s=%s'%(k,v) for k,v in kw.items()),flush=True)
def burn(sec):
    t=time.thread_time()
    while time.thread_time()-t<sec: hashlib.sha256(os.urandom(32)).digest()
R=os.environ['RATEDB_URL'];DL=int(os.environ.get('RATEDB_DEADLINE_MS','800'))/1000
def rules():
    n=0;last=0
    while True:
        t=time.time();burn(0.3);d=time.time()-t;n+=1
        if d>2 and t-last>60: last=t;log('WARN','pricing rules recompile slow',rules=1284,took_ms=int(d*1000))
        elif d<=2 and n%120==0: log('INFO','pricing rules recompiled',rules=1284,promotions=37)
        time.sleep(0.7)
class H(http.server.BaseHTTPRequestHandler):
    def ok(s,c,b):
        b=json.dumps(b).encode();s.send_response(c);s.send_header('content-length',str(len(b)));s.end_headers();s.wfile.write(b)
    def do_GET(s):
        if s.path=='/healthz': return s.ok(200,{'ok':True})
        t0=time.time();sku=s.path.split('sku=')[-1]
        try:
            burn(0.03)
            rem=DL-(time.time()-t0)
            if rem<=0.01: raise TimeoutError('timed out')
            d=json.loads(urllib.request.urlopen(R+'/v1/rates?sku='+sku,timeout=rem).read())
            burn(0.02)
            if time.time()-t0>DL: raise TimeoutError('timed out')
            s.ok(200,{'sku':sku,'price':d['base']})
            log('INFO','GET /v1/price 200',sku=sku,ms=int((time.time()-t0)*1000))
        except Exception as e:
            s.ok(504,{'error':'upstream timeout'})
            log('ERROR','GET /v1/price 504: ratedb query exceeded deadline',sku=sku,deadline_ms=int(DL*1000),elapsed_ms=int((time.time()-t0)*1000),err=str(e))
    def log_message(s,*a): pass
threading.Thread(target=rules,daemon=True).start()
log('INFO','pricing-api %s listening on :8080'%V,ratedb=R,deadline_ms=int(DL*1000))
http.server.ThreadingHTTPServer(('',8080),H).serve_forever()
PY
)

RATEDB=$(pyapp <<'PY'
import http.server,json,time,random,threading,os
def ts(): return time.strftime('%Y-%m-%dT%H:%M:%SZ',time.gmtime())
C='/etc/ratedb/ratedb.conf';cfg={};lat=[];lk=threading.Lock();clients={}
def load():
    d={}
    for l in open(C):
        l=l.strip()
        if l and not l.startswith('#') and '=' in l: k,v=l.split('=',1);d[k.strip()]=v.strip()
    return d
def watch():
    global cfg
    while True:
        time.sleep(10)
        try: n=load()
        except Exception: continue
        if n!=cfg:
            ch=sorted(k for k in set(n)|set(cfg) if n.get(k)!=cfg.get(k))
            print(ts(),'INFO configuration reloaded from %s (changed: %s)'%(C,', '.join('%s=%s'%(k,n.get(k)) for k in ch)),flush=True)
            cfg=n
def stats():
    while True:
        time.sleep(60)
        with lk:
            l=sorted(lat) or [0.0];n=len(lat)
            print(ts(),'INFO 60s: queries=%d p50=%.1fms p99=%.1fms max=%.1fms clients=%s'%(n,l[n//2 if n else 0]*1000,l[max(0,int(n*0.99)-1)]*1000,l[-1]*1000,','.join(sorted(clients))),flush=True)
            lat.clear();clients.clear()
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(s):
        if s.path=='/healthz':
            s.send_response(200);s.end_headers();s.wfile.write(b'ok');return
        t=time.time();time.sleep(random.uniform(0.0008,0.003))
        b=json.dumps({'base':round(random.uniform(3,120),2),'currency':'EUR'}).encode()
        s.send_response(200);s.send_header('content-length',str(len(b)));s.end_headers();s.wfile.write(b)
        d=time.time()-t
        with lk: lat.append(d);clients[s.client_address[0]]=1
        if d*1000>float(cfg.get('slow_query_ms','50')): print(ts(),'WARN slow query %.1fms from %s'%(d*1000,s.client_address[0]),flush=True)
    def log_message(s,*a): pass
cfg=load()
threading.Thread(target=watch,daemon=True).start();threading.Thread(target=stats,daemon=True).start()
print(ts(),'INFO ratedb 11.4 ready: 48211 rate rows loaded, max_connections=%s, slow_query_ms=%s'%(cfg.get('max_connections'),cfg.get('slow_query_ms')),flush=True)
http.server.ThreadingHTTPServer(('',8080),H).serve_forever()
PY
)

CHECKOUT=$(pyapp <<'PY'
import os,time,random,threading,urllib.request,urllib.error,http.server
def ts(): return time.strftime('%Y-%m-%dT%H:%M:%SZ',time.gmtime())
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(s): s.send_response(200);s.end_headers();s.wfile.write(b'ok')
    def log_message(s,*a): pass
threading.Thread(target=http.server.ThreadingHTTPServer(('',8080),H).serve_forever,daemon=True).start()
U=os.environ['PRICING_URL']
print(ts(),'INFO checkout-web 7.2.0 started, pricing=%s'%U,flush=True)
while True:
    cart='c-%06x'%random.getrandbits(24);sku='SKU-%05d'%random.randint(1,99999);t=time.time()
    try:
        urllib.request.urlopen('%s/v1/price?sku=%s'%(U,sku),timeout=3).read()
        print(ts(),'INFO cart %s priced %s in %dms'%(cart,sku,(time.time()-t)*1000),flush=True)
    except urllib.error.HTTPError as e:
        print(ts(),'WARN cart %s: price lookup for %s failed: pricing-api %d %s, showing "prices temporarily unavailable"'%(cart,sku,e.code,e.reason),flush=True)
    except Exception as e:
        print(ts(),'WARN cart %s: price lookup for %s failed: %s'%(cart,sku,e),flush=True)
    time.sleep(random.uniform(1,2.5))
PY
)

SFTP=$(pyapp <<'PY'
import time,sys
def ts(): return time.strftime('%Y-%m-%d %H:%M:%S',time.gmtime())
print(ts(),'INFO sftp-poller 0.9.3 polling sftp://drop.supplier-edi.example:22/outbound every 300s',flush=True)
time.sleep(5)
print(ts(),'ERROR paramiko.ssh_exception.SSHException: Error reading SSH protocol banner[Errno 104] Connection reset by peer',flush=True)
print(ts(),'FATAL giving up after 1 attempt(s)',flush=True)
sys.exit(2)
PY
)

IDLE=$(pyapp <<'PY'
import time
def ts(): return time.strftime('%Y-%m-%d %H:%M:%S',time.gmtime())
print(ts(),'INFO scheduler heartbeat ok, 0 DAGs queued',flush=True)
while True:
    time.sleep(120);print(ts(),'INFO scheduler heartbeat ok, 0 DAGs queued',flush=True)
PY
)

apply <<EOF
apiVersion: v1
kind: ConfigMap
metadata: {name: ratedb-config, namespace: pricing}
data:
  ratedb.conf: |
    max_connections = 200
    slow_query_ms = 50
    shared_buffers_mb = 64
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: ratedb, namespace: pricing, labels: {app: ratedb}}
spec:
  replicas: 1
  strategy: {type: Recreate}
  selector: {matchLabels: {app: ratedb}}
  template:
    metadata: {labels: {app: ratedb}}
    spec:
      containers:
      - name: ratedb
        image: python:3.12-alpine
        imagePullPolicy: IfNotPresent
        command: ["python","-c",'$RATEDB']
        ports: [{name: db, containerPort: 8080}]
        readinessProbe: {httpGet: {path: /healthz, port: db}, periodSeconds: 5}
        volumeMounts: [{name: conf, mountPath: /etc/ratedb}]
        resources: {requests: {cpu: 20m, memory: 32Mi}}
      volumes:
      - name: conf
        configMap: {name: ratedb-config}
---
apiVersion: v1
kind: Service
metadata: {name: ratedb, namespace: pricing}
spec:
  selector: {app: ratedb}
  ports: [{name: db, port: 8080, targetPort: db}]
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: pricing-api, namespace: pricing, labels: {app: pricing-api}, annotations: {kubernetes.io/change-cause: "4.6.0"}}
spec:
  replicas: 2
  selector: {matchLabels: {app: pricing-api}}
  template:
    metadata: {labels: {app: pricing-api}}
    spec:
      containers:
      - name: api
        image: python:3.12-alpine
        imagePullPolicy: IfNotPresent
        command: ["python","-c",'$PRICING']
        env:
        - {name: APP_VERSION, value: "4.6.0"}
        - {name: RATEDB_URL, value: "http://ratedb.pricing.svc.cluster.local:8080"}
        - {name: RATEDB_DEADLINE_MS, value: "800"}
        - {name: LOG_FORMAT, value: text}
        ports: [{name: http, containerPort: 8080}]
        readinessProbe: {httpGet: {path: /healthz, port: http}, periodSeconds: 10, timeoutSeconds: 5, failureThreshold: 6}
        resources: {requests: {cpu: 20m, memory: 48Mi}}
---
apiVersion: v1
kind: Service
metadata: {name: pricing-api, namespace: pricing}
spec:
  selector: {app: pricing-api}
  ports: [{name: http, port: 80, targetPort: http}]
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: checkout-web, namespace: buy-flow, labels: {app: checkout-web}}
spec:
  replicas: 2
  selector: {matchLabels: {app: checkout-web}}
  template:
    metadata: {labels: {app: checkout-web}}
    spec:
      containers:
      - name: web
        image: python:3.12-alpine
        imagePullPolicy: IfNotPresent
        command: ["python","-c",'$CHECKOUT']
        env: [{name: PRICING_URL, value: "http://pricing-api.pricing.svc.cluster.local"}]
        ports: [{name: http, containerPort: 8080}]
        readinessProbe: {httpGet: {path: /healthz, port: http}, periodSeconds: 5}
        resources: {requests: {cpu: 10m, memory: 32Mi}, limits: {cpu: 200m, memory: 96Mi}}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: sftp-poller, namespace: etl-legacy, labels: {app: sftp-poller}}
spec:
  replicas: 1
  selector: {matchLabels: {app: sftp-poller}}
  template:
    metadata: {labels: {app: sftp-poller}}
    spec:
      containers:
      - name: poller
        image: python:3.12-alpine
        imagePullPolicy: IfNotPresent
        command: ["python","-c",'$SFTP']
        resources: {requests: {cpu: 5m, memory: 16Mi}, limits: {memory: 64Mi}}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: airflow-scheduler, namespace: etl-legacy, labels: {app: airflow-scheduler}}
spec:
  replicas: 1
  strategy: {type: RollingUpdate, rollingUpdate: {maxSurge: 1, maxUnavailable: 0}}
  selector: {matchLabels: {app: airflow-scheduler}}
  template:
    metadata: {labels: {app: airflow-scheduler}}
    spec:
      containers:
      - name: scheduler
        image: python:3.12-alpine
        imagePullPolicy: IfNotPresent
        command: ["python","-c",'$IDLE']
        resources: {requests: {cpu: 5m, memory: 16Mi}, limits: {memory: 64Mi}}
EOF

kubectl -n pricing rollout status deploy/ratedb --timeout=180s >/dev/null
kubectl -n pricing rollout status deploy/pricing-api --timeout=180s >/dev/null
kubectl -n buy-flow rollout status deploy/checkout-web --timeout=180s >/dev/null
kubectl -n etl-legacy rollout status deploy/airflow-scheduler --timeout=180s >/dev/null
kubectl -n etl-legacy set image deploy/airflow-scheduler scheduler=apache/airflow:2.10.9-python3.12-slim-acme >/dev/null
sleep 60
# platform baseline lands in the namespace
apply <<EOF
apiVersion: v1
kind: LimitRange
metadata: {name: container-defaults, namespace: pricing, labels: {platform.acme.io/baseline: "v3"}}
spec:
  limits:
  - type: Container
    default: {cpu: 100m, memory: 256Mi}
    defaultRequest: {cpu: 50m, memory: 64Mi}
EOF
sleep 75
kubectl -n pricing patch configmap ratedb-config --type=merge -p '{"data":{"ratedb.conf":"max_connections = 200\nslow_query_ms = 20\nshared_buffers_mb = 64\n"}}' >/dev/null
sleep 75
kubectl -n pricing patch deploy pricing-api --type=json -p '[
 {"op":"replace","path":"/spec/template/spec/containers/0/env/3/value","value":"json"},
 {"op":"replace","path":"/spec/template/spec/containers/0/env/0/value","value":"4.6.1"},
 {"op":"add","path":"/metadata/annotations/kubernetes.io~1change-cause","value":"4.6.1: structured JSON logs"}]' >/dev/null
kubectl -n pricing rollout status deploy/pricing-api --timeout=240s >/dev/null
echo "injected ho5-cpu-default"

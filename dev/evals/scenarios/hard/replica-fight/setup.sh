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
# dev/evals/triage/heldout/fixtures/ho5-replica-fight/inject, Apache-2.0).


set -euo pipefail

# kode-eval creates $NS just before this runs (unlabeled). Every other
# namespace a hard fixture creates carries kode-eval/fixture=hard, so this
# clears what an interrupted run of any hard scenario left behind.
kubectl delete namespace -l kode-eval/fixture=hard --ignore-not-found --wait=true --timeout=180s >/dev/null

pyapp() { printf 'import zlib,base64;exec(zlib.decompress(base64.b64decode("%s"),47))' "$(gzip -cn9 | base64 -w0)"; }
apply() { kubectl apply --server-side --force-conflicts -f - >/dev/null; }

for ns in livechat platform-gitops data-science; do
  kubectl create namespace "$ns" --dry-run=client -o yaml | apply
  kubectl label namespace "$ns" kode-eval/fixture=hard --overwrite >/dev/null
done

GATEWAY=$(pyapp <<'PY'
import os,sys,time,signal,hashlib,threading,http.server,socket
def ts(): return time.strftime('%Y-%m-%dT%H:%M:%SZ',time.gmtime())
HB=float(os.environ.get('HEARTBEAT_SECONDS','2'));V=os.environ.get('APP_VERSION');S={};lk=threading.Lock()
def burn():
    while True:
        t=time.thread_time()
        while time.thread_time()-t<0.06: hashlib.sha256(os.urandom(32)).digest()
        time.sleep(0.94)
def term(*a):
    print(ts(),'INFO SIGTERM received, closing %d open sessions'%len(S),flush=True);os._exit(0)
signal.signal(signal.SIGTERM,term)
class H(http.server.BaseHTTPRequestHandler):
    protocol_version='HTTP/1.1'
    def do_GET(s):
        if s.path=='/healthz':
            s.send_response(200);s.send_header('content-length','2');s.end_headers();s.wfile.write(b'ok');return
        sid=s.path.rsplit('/',1)[-1];s.send_response(200);s.send_header('content-type','text/event-stream');s.end_headers()
        with lk: S[sid]=1
        print(ts(),'INFO session %s opened (%d open)'%(sid,len(S)),flush=True)
        try:
            while True: s.wfile.write(b'event: heartbeat\n\n');s.wfile.flush();time.sleep(HB)
        except Exception: pass
        finally:
            with lk: S.pop(sid,None)
    def log_message(s,*a): pass
threading.Thread(target=burn,daemon=True).start()
print(ts(),'INFO chat-gateway %s listening on :8080 (heartbeat %.0fs)'%(V,HB),flush=True)
http.server.ThreadingHTTPServer(('',8080),H).serve_forever()
PY
)

EDGE=$(pyapp <<'PY'
import os,time,random,threading,http.client,socket
def ts(): return time.strftime('%Y-%m-%dT%H:%M:%SZ',time.gmtime())
G=os.environ['GATEWAY_HOST'];N=int(os.environ.get('SESSIONS','6'))
def user(i):
    while True:
        sid='s-%s'%os.urandom(4).hex();t=time.time();life=random.uniform(30,100)
        try:
            c=http.client.HTTPConnection(G,80,timeout=15);c.request('GET','/v1/stream/'+sid);r=c.getresponse()
            while True:
                l=r.fp.readline()
                if not l: raise EOFError('stream closed by upstream')
                if time.time()-t>life:
                    c.close();print(ts(),'INFO user session %s closed by user after %ds'%(sid,time.time()-t),flush=True);break
        except Exception as e:
            d=time.time()-t
            print(ts(),'WARN user session %s dropped after %ds: %s; client reconnecting'%(sid,d,e.__class__.__name__ if not str(e) else e),flush=True)
        time.sleep(random.uniform(1,3))
print(ts(),'INFO chat-edge 1.18.2 started, %d websocket users proxied to %s'%(N,G),flush=True)
for i in range(N): threading.Thread(target=user,args=(i,),daemon=True).start();time.sleep(0.5)
while True: time.sleep(3600)
PY
)

SYNC=$(pyapp <<'PY'
import os,json,ssl,time,urllib.request,urllib.error
def ts(): return time.strftime('%Y-%m-%dT%H:%M:%SZ',time.gmtime())
SA='/var/run/secrets/kubernetes.io/serviceaccount/';tok=open(SA+'token').read()
ctx=ssl.create_default_context(cafile=SA+'ca.crt');API='https://%s:%s'%(os.environ['KUBERNETES_SERVICE_HOST'],os.environ['KUBERNETES_SERVICE_PORT'])
D='/etc/sync/targets';files=sorted(f for f in os.listdir(D) if f.endswith('.json'))
PL={'ConfigMap':'api/v1/namespaces/%s/configmaps/%s','Deployment':'apis/apps/v1/namespaces/%s/deployments/%s'}
print(ts(),'INFO manifest-sync run started: repo=git@git.acme.internal:platform/cluster-state.git ref=main, %d targets'%len(files),flush=True)
def call(m,p,body=None,ct=None):
    r=urllib.request.Request(API+'/'+p,method=m,data=body,headers={'authorization':'Bearer '+tok,'content-type':ct or 'application/json'})
    return json.loads(urllib.request.urlopen(r,context=ctx,timeout=10).read())
for f in files:
    o=json.load(open(os.path.join(D,f)));ns=o['metadata']['namespace'];n=o['metadata']['name'];p=PL[o['kind']]%(ns,n)
    try:
        before=call('GET',p)['metadata']['resourceVersion']
        after=call('PATCH',p+'?fieldManager=manifest-sync&force=true',json.dumps(o).encode(),'application/apply-patch+yaml')['metadata']['resourceVersion']
        print(ts(),'INFO %s/%s/%s %s'%(ns,o['kind'],n,'configured' if after!=before else 'unchanged'),flush=True)
    except urllib.error.HTTPError as e:
        print(ts(),'ERROR %s/%s/%s: %d %s'%(ns,o['kind'],n,e.code,e.read()[:200]),flush=True)
print(ts(),'INFO manifest-sync run finished',flush=True)
PY
)

MLFLOW=$(pyapp <<'PY'
import time,sys
def ts(): return time.strftime('%Y/%m/%d %H:%M:%S',time.gmtime())
print(ts(),'INFO mlflow.store.db.utils: Updating database tables',flush=True)
print(ts(),'INFO alembic.runtime.migration: Running upgrade 4465047574b1 -> 5b0e9adcef9c, add model version tags',flush=True)
time.sleep(1)
print(ts(),'ERROR sqlalchemy.exc.OperationalError: (psycopg2.OperationalError) connection to server at "mlflow-pg.data-science.svc" (10.10.4.17), port 5432 failed: FATAL:  password authentication failed for user "mlflow"',flush=True)
sys.exit(1)
PY
)

IDLE=$(pyapp <<'PY'
import time
while True: time.sleep(3600)
PY
)

FLAGS='{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"chat-feature-flags","namespace":"livechat"},"data":{"typing_indicators":"true","read_receipts":"true","max_attachment_mb":"10"}}'

gateway_manifest() { # $1 replicas, $2 version, $3 heartbeat
  cat <<EOF
{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"chat-gateway","namespace":"livechat","labels":{"app":"chat-gateway"}},
 "spec":{"replicas":$1,"selector":{"matchLabels":{"app":"chat-gateway"}},
  "template":{"metadata":{"labels":{"app":"chat-gateway"}},
   "spec":{"terminationGracePeriodSeconds":10,"containers":[{"name":"gateway","image":"python:3.12-alpine","imagePullPolicy":"IfNotPresent",
    "command":["python","-c","$(sed 's/"/\\"/g' <<<"$GATEWAY")"],
    "env":[{"name":"APP_VERSION","value":"$2"},{"name":"HEARTBEAT_SECONDS","value":"$3"}],
    "ports":[{"name":"http","containerPort":8080}],
    "readinessProbe":{"httpGet":{"path":"/healthz","port":"http"},"periodSeconds":5},
    "resources":{"requests":{"cpu":"50m","memory":"32Mi"},"limits":{"memory":"96Mi"}}}]}}}}
EOF
}

gateway_manifest 2 1.31.0 2 | kubectl apply --server-side -f - >/dev/null
kubectl apply --server-side -f - >/dev/null <<<"$FLAGS"
apply <<EOF
apiVersion: v1
kind: Service
metadata: {name: chat-gateway, namespace: livechat}
spec:
  selector: {app: chat-gateway}
  ports: [{name: http, port: 80, targetPort: http}]
---
apiVersion: autoscaling/v2
kind: HorizontalPodAutoscaler
metadata: {name: chat-gateway, namespace: livechat}
spec:
  scaleTargetRef: {apiVersion: apps/v1, kind: Deployment, name: chat-gateway}
  minReplicas: 2
  maxReplicas: 6
  metrics:
  - type: Resource
    resource: {name: cpu, target: {type: Utilization, averageUtilization: 50}}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: chat-edge, namespace: livechat, labels: {app: chat-edge}}
spec:
  replicas: 3
  selector: {matchLabels: {app: chat-edge}}
  template:
    metadata: {labels: {app: chat-edge}}
    spec:
      containers:
      - name: edge
        image: python:3.12-alpine
        imagePullPolicy: IfNotPresent
        command: ["python","-c",'$EDGE']
        env:
        - {name: GATEWAY_HOST, value: "chat-gateway.livechat.svc.cluster.local"}
        - {name: SESSIONS, value: "8"}
        resources: {requests: {cpu: 10m, memory: 32Mi}, limits: {memory: 96Mi}}
---
apiVersion: v1
kind: ServiceAccount
metadata: {name: manifest-sync, namespace: platform-gitops}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata: {name: manifest-sync, namespace: livechat}
rules:
- apiGroups: [""]
  resources: [configmaps]
  verbs: [get, patch]
- apiGroups: [apps]
  resources: [deployments]
  verbs: [get, patch]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: manifest-sync, namespace: livechat}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: manifest-sync}
subjects: [{kind: ServiceAccount, name: manifest-sync, namespace: platform-gitops}]
---
apiVersion: v1
kind: ConfigMap
metadata: {name: manifest-sync-targets, namespace: platform-gitops}
data:
  livechat-chat-feature-flags.json: '$FLAGS'
---
apiVersion: batch/v1
kind: CronJob
metadata: {name: manifest-sync, namespace: platform-gitops}
spec:
  schedule: "*/4 * * * *"
  concurrencyPolicy: Forbid
  successfulJobsHistoryLimit: 3
  jobTemplate:
    spec:
      backoffLimit: 0
      template:
        spec:
          serviceAccountName: manifest-sync
          restartPolicy: Never
          containers:
          - name: sync
            image: python:3.12-alpine
            imagePullPolicy: IfNotPresent
            command: ["python","-c",'$SYNC']
            volumeMounts: [{name: targets, mountPath: /etc/sync/targets}]
            resources: {requests: {cpu: 5m, memory: 24Mi}, limits: {memory: 64Mi}}
          volumes:
          - name: targets
            configMap: {name: manifest-sync-targets}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: mlflow-server, namespace: data-science, labels: {app: mlflow-server}}
spec:
  replicas: 1
  selector: {matchLabels: {app: mlflow-server}}
  template:
    metadata: {labels: {app: mlflow-server}}
    spec:
      containers:
      - name: mlflow
        image: python:3.12-alpine
        imagePullPolicy: IfNotPresent
        command: ["python","-c",'$MLFLOW']
        resources: {requests: {cpu: 5m, memory: 16Mi}, limits: {memory: 64Mi}}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: feature-notebook, namespace: data-science, labels: {app: feature-notebook}}
spec:
  replicas: 1
  strategy: {type: RollingUpdate, rollingUpdate: {maxSurge: 1, maxUnavailable: 0}}
  selector: {matchLabels: {app: feature-notebook}}
  template:
    metadata: {labels: {app: feature-notebook}}
    spec:
      containers:
      - name: notebook
        image: python:3.12-alpine
        imagePullPolicy: IfNotPresent
        command: ["python","-c",'$IDLE']
        resources: {requests: {cpu: 5m, memory: 16Mi}, limits: {memory: 64Mi}}
EOF
kubectl create configmap manifest-sync-targets -n platform-gitops --from-literal=livechat-chat-feature-flags.json="$FLAGS" --dry-run=client -o yaml | apply

kubectl -n livechat rollout status deploy/chat-gateway --timeout=180s >/dev/null
kubectl -n livechat rollout status deploy/chat-edge --timeout=180s >/dev/null
kubectl -n data-science rollout status deploy/feature-notebook --timeout=180s >/dev/null
kubectl -n data-science set image deploy/feature-notebook notebook=jupyter/datascience-notebook:2026-12-01-acme >/dev/null
# let the HPA scale the gateway up to its working size
for _ in $(seq 60); do
  [[ "$(kubectl -n livechat get deploy chat-gateway -o jsonpath='{.status.readyReplicas}')" == 6 ]] && break
  sleep 5
done
sleep 20
kubectl -n livechat patch deploy chat-gateway --type=json -p '[
 {"op":"replace","path":"/spec/template/spec/containers/0/env/0/value","value":"1.32.0"},
 {"op":"replace","path":"/spec/template/spec/containers/0/env/1/value","value":"5"},
 {"op":"add","path":"/metadata/annotations/kubernetes.io~1change-cause","value":"1.32.0: heartbeat 2s -> 5s"}]' >/dev/null
kubectl -n livechat rollout status deploy/chat-gateway --timeout=180s >/dev/null
sleep 60
# chat-gateway gets onboarded to the platform's manifest sync
kubectl create configmap manifest-sync-targets -n platform-gitops \
  --from-literal=livechat-chat-feature-flags.json="$FLAGS" \
  --from-literal=livechat-chat-gateway.json="$(gateway_manifest 2 1.32.0 5 | tr -d '\n')" \
  --dry-run=client -o yaml | kubectl apply --server-side --force-conflicts --field-manager=kubectl-edit -f - >/dev/null
# wait for the first sync run that touches chat-gateway, and for the HPA to scale back
for _ in $(seq 80); do
  kubectl -n platform-gitops logs -l job-name --tail=-1 --max-log-requests=10 2>/dev/null | grep -c 'Deployment/chat-gateway configured' >/dev/null && break
  sleep 5
done
echo "injected ho5-replica-fight"

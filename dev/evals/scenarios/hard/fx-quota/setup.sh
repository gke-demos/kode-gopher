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
# dev/evals/triage/heldout/fixtures/ho5-fx-quota/inject, Apache-2.0).


set -euo pipefail

# kode-eval creates $NS just before this runs (unlabeled). Every other
# namespace a hard fixture creates carries kode-eval/fixture=hard, so this
# clears what an interrupted run of any hard scenario left behind.
kubectl delete namespace -l kode-eval/fixture=hard --ignore-not-found --wait=true --timeout=180s >/dev/null

pyapp() { printf 'import zlib,base64;exec(zlib.decompress(base64.b64decode("%s"),47))' "$(gzip -cn9 | base64 -w0)"; }
apply() { kubectl apply --server-side --force-conflicts -f - >/dev/null; }

for ns in cross-border fx-rates seller-tools seo-tools; do
  kubectl create namespace "$ns" --dry-run=client -o yaml | apply
  kubectl label namespace "$ns" kode-eval/fixture=hard --overwrite >/dev/null
done

FX=$(pyapp <<'PY'
import http.server,json,time,random,threading,re
def ts(): return time.strftime('%Y-%m-%dT%H:%M:%SZ',time.gmtime())
C='/etc/fx-rates/quotas.conf';Q={};cnt={};thr={};warned=set();lk=threading.Lock();win=[int(time.time()//60)]
CUR=['USD','GBP','CHF','SEK','PLN','JPY','CAD','AUD','DKK','NOK','CZK','HUF']
def load():
    d={}
    for l in open(C):
        m=re.match(r'^\s*([a-z0-9-]+)\s*=\s*(\d+)',l)
        if m: d[m.group(1)]=int(m.group(2))
    return d
def desc(q): return '%d clients (%s)'%(len(q),', '.join('%s=%d/min'%(k,v) for k,v in sorted(q.items())))
def watch():
    global Q
    while True:
        time.sleep(10)
        try: n=load()
        except Exception: continue
        if n!=Q: Q=n;print(ts(),'INFO quota config reloaded: %s'%desc(Q),flush=True)
def roll():
    while True:
        time.sleep(1);w=int(time.time()//60)
        if w!=win[0]:
            with lk:
                if cnt: print(ts(),'INFO quota window %s: %s'%(time.strftime('%H:%M',time.gmtime(win[0]*60)),', '.join('%s=%d/%d%s'%(k,cnt[k],Q.get(k,60),' (%d throttled)'%thr[k] if thr.get(k) else '') for k in sorted(cnt))),flush=True)
                cnt.clear();thr.clear();warned.clear();win[0]=w
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(s):
        if s.path=='/healthz': s.send_response(200);s.end_headers();s.wfile.write(b'ok');return
        c=s.headers.get('x-client-id','anonymous')
        with lk:
            cnt[c]=cnt.get(c,0)+1;over=cnt[c]>Q.get(c,60)
            if over:
                thr[c]=thr.get(c,0)+1
                if c not in warned: warned.add(c);print(ts(),'WARN client %s exceeded its quota of %d requests/min, throttling until %s'%(c,Q.get(c,60),time.strftime('%H:%M:00',time.gmtime((win[0]+1)*60))),flush=True)
        if over:
            s.send_response(429);s.send_header('retry-after',str(60-int(time.time())%60));s.end_headers();s.wfile.write(b'{"error":"rate_limited"}');return
        if s.path.startswith('/v1/rates/all'): b={'base':'EUR','rates':{k:round(random.uniform(0.5,160),4) for k in CUR}}
        else: b={'pair':s.path.split('pair=')[-1].split('&')[0],'rate':round(random.uniform(0.5,160),4)}
        b=json.dumps(b).encode();s.send_response(200);s.send_header('content-length',str(len(b)));s.end_headers();s.wfile.write(b)
    def log_message(s,*a): pass
Q=load();threading.Thread(target=watch,daemon=True).start();threading.Thread(target=roll,daemon=True).start()
print(ts(),'INFO fx-rates 5.1.2 serving ECB+vendor blended rates on :8080, loaded quotas: %s'%desc(Q),flush=True)
http.server.ThreadingHTTPServer(('',8080),H).serve_forever()
PY
)

CHECKOUT_OLD=$(pyapp <<'PY'
import os,json,time,random,threading,urllib.request,urllib.error,http.server
def ts(): return time.strftime('%Y-%m-%dT%H:%M:%SZ',time.gmtime())
F=os.environ['FX_URL'];V=os.environ['APP_VERSION'];R={}
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(s): s.send_response(200);s.end_headers();s.wfile.write(b'ok')
    def log_message(s,*a): pass
threading.Thread(target=http.server.ThreadingHTTPServer(('',8080),H).serve_forever,daemon=True).start()
def refresh():
    while True:
        try:
            R.update(json.loads(urllib.request.urlopen(urllib.request.Request(F+'/v1/rates/all?base=EUR',headers={'x-client-id':'intl-checkout'}),timeout=3).read())['rates'])
            print(ts(),'INFO fx table refreshed: %d currencies'%len(R),flush=True)
        except Exception as e: print(ts(),'WARN fx table refresh failed: %s (keeping cached rates)'%e,flush=True)
        time.sleep(60)
threading.Thread(target=refresh,daemon=True).start()
print(ts(),'INFO intl-checkout %s listening on :8080'%V,flush=True)
time.sleep(3)
while True:
    o=random.randint(8800000,8899999);c=random.choice(list(R) or ['GBP']);n=random.randint(1,9)
    print(ts(),'INFO checkout order=%d currency=%s items=%d total=%.2f ok'%(o,c,n,random.uniform(10,900)),flush=True)
    time.sleep(random.uniform(1,2))
PY
)

CHECKOUT_NEW=$(pyapp <<'PY'
import os,json,time,random,threading,urllib.request,urllib.error,http.server
def ts(): return time.strftime('%Y-%m-%dT%H:%M:%SZ',time.gmtime())
F=os.environ['FX_URL'];V=os.environ['APP_VERSION']
L=['en-GB','de-CH','fr-CH','sv-SE','pl-PL','ja-JP','en-CA','en-AU','da-DK','nb-NO','cs-CZ','hu-HU']
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(s): s.send_response(200);s.end_headers();s.wfile.write(b'ok')
    def log_message(s,*a): pass
threading.Thread(target=http.server.ThreadingHTTPServer(('',8080),H).serve_forever,daemon=True).start()
def rate(pair,loc,line):
    return json.loads(urllib.request.urlopen(urllib.request.Request('%s/v1/rate?pair=%s&locale=%s&line=%d'%(F,pair,loc,line),headers={'x-client-id':'intl-checkout'}),timeout=3).read())['rate']
print(ts(),'INFO intl-checkout %s listening on :8080'%V,flush=True)
while True:
    o=random.randint(8800000,8899999);loc=random.choice(L);n=random.randint(4,12);pair='EUR-'+random.choice(['USD','GBP','CHF','SEK','PLN','JPY','CAD','AUD','DKK','NOK','CZK','HUF'])
    try:
        for i in range(n): rate(pair,loc,i)
        print(ts(),'INFO checkout order=%d locale=%s items=%d total=%.2f ok'%(o,loc,n,random.uniform(10,900)),flush=True)
    except urllib.error.HTTPError as e:
        print(ts(),'ERROR checkout order=%d locale=%s failed: fx-rates returned %d %s for %s, cannot price order'%(o,loc,e.code,e.reason,pair),flush=True)
    except Exception as e:
        print(ts(),'ERROR checkout order=%d failed: fx-rates: %s'%(o,e),flush=True)
    time.sleep(random.uniform(0.3,0.8))
PY
)

MSYNC=$(pyapp <<'PY'
import os,json,time,random,urllib.request
def ts(): return time.strftime('%Y-%m-%dT%H:%M:%SZ',time.gmtime())
F=os.environ['FX_URL']
print(ts(),'INFO marketplace-sync 0.8.0: syncing seller payout currencies every 20s',flush=True)
while True:
    try:
        urllib.request.urlopen(urllib.request.Request(F+'/v1/rates/all?base=EUR',headers={'x-client-id':'marketplace-sync'}),timeout=3).read()
        print(ts(),'INFO synced payout currency table for %d sellers'%random.randint(1900,2100),flush=True)
    except Exception as e: print(ts(),'WARN fx sync failed: %s'%e,flush=True)
    time.sleep(20)
PY
)

CRAWL=$(pyapp <<'PY'
import time,sys
def ts(): return time.strftime('%Y-%m-%dT%H:%M:%SZ',time.gmtime())
print(ts(),'INFO sitemap-crawler 2.0.1 crawling https://www.acme-shop.example/sitemap-index.xml',flush=True)
time.sleep(3)
print(ts(),'ERROR lxml.etree.XMLSyntaxError: Opening and ending tag mismatch: url line 4021 and urlset, line 4022, column 10',flush=True)
sys.exit(1)
PY
)

LH=$(pyapp <<'PY'
import time,sys
def ts(): return time.strftime('%Y-%m-%dT%H:%M:%SZ',time.gmtime())
print(ts(),'INFO lighthouse audit: 40 URLs, budget LCP<2.5s',flush=True)
time.sleep(2)
print(ts(),'ERROR budget exceeded on 7/40 URLs (worst: /category/outdoor LCP 4.1s); failing run',flush=True)
sys.exit(1)
PY
)

apply <<EOF
apiVersion: v1
kind: ConfigMap
metadata: {name: fx-quotas, namespace: fx-rates}
data:
  quotas.conf: |
    # requests per minute per x-client-id
    intl-checkout = 600
    marketplace-sync = 600
    statements = 120
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: fx-rates, namespace: fx-rates, labels: {app: fx-rates}}
spec:
  replicas: 1
  selector: {matchLabels: {app: fx-rates}}
  template:
    metadata: {labels: {app: fx-rates}}
    spec:
      containers:
      - name: fx
        image: python:3.12-alpine
        imagePullPolicy: IfNotPresent
        command: ["python","-c",'$FX']
        ports: [{name: http, containerPort: 8080}]
        readinessProbe: {httpGet: {path: /healthz, port: http}, periodSeconds: 5}
        volumeMounts: [{name: quotas, mountPath: /etc/fx-rates}]
        resources: {requests: {cpu: 20m, memory: 32Mi}, limits: {memory: 96Mi}}
      volumes:
      - name: quotas
        configMap: {name: fx-quotas}
---
apiVersion: v1
kind: Service
metadata: {name: fx-rates, namespace: fx-rates}
spec:
  selector: {app: fx-rates}
  ports: [{name: http, port: 80, targetPort: http}]
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: intl-checkout, namespace: cross-border, labels: {app: intl-checkout}, annotations: {kubernetes.io/change-cause: "2.8.4"}}
spec:
  replicas: 3
  selector: {matchLabels: {app: intl-checkout}}
  template:
    metadata: {labels: {app: intl-checkout}}
    spec:
      containers:
      - name: checkout
        image: python:3.12-alpine
        imagePullPolicy: IfNotPresent
        command: ["python","-c",'$CHECKOUT_OLD']
        env:
        - {name: APP_VERSION, value: "2.8.4"}
        - {name: FX_URL, value: "http://fx-rates.fx-rates.svc.cluster.local"}
        ports: [{name: http, containerPort: 8080}]
        readinessProbe: {httpGet: {path: /healthz, port: http}, periodSeconds: 5}
        resources: {requests: {cpu: 10m, memory: 32Mi}, limits: {memory: 96Mi}}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: marketplace-sync, namespace: seller-tools, labels: {app: marketplace-sync}}
spec:
  replicas: 1
  selector: {matchLabels: {app: marketplace-sync}}
  template:
    metadata: {labels: {app: marketplace-sync}}
    spec:
      containers:
      - name: sync
        image: python:3.12-alpine
        imagePullPolicy: IfNotPresent
        command: ["python","-c",'$MSYNC']
        env: [{name: FX_URL, value: "http://fx-rates.fx-rates.svc.cluster.local"}]
        resources: {requests: {cpu: 5m, memory: 24Mi}, limits: {memory: 64Mi}}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: sitemap-crawler, namespace: seo-tools, labels: {app: sitemap-crawler}}
spec:
  replicas: 1
  selector: {matchLabels: {app: sitemap-crawler}}
  template:
    metadata: {labels: {app: sitemap-crawler}}
    spec:
      containers:
      - name: crawler
        image: python:3.12-alpine
        imagePullPolicy: IfNotPresent
        command: ["python","-c",'$CRAWL']
        resources: {requests: {cpu: 5m, memory: 16Mi}, limits: {memory: 64Mi}}
---
apiVersion: batch/v1
kind: Job
metadata: {name: lighthouse-audit-1214, namespace: seo-tools}
spec:
  backoffLimit: 0
  template:
    spec:
      restartPolicy: Never
      containers:
      - name: audit
        image: python:3.12-alpine
        imagePullPolicy: IfNotPresent
        command: ["python","-c",'$LH']
        resources: {requests: {cpu: 5m, memory: 16Mi}, limits: {memory: 64Mi}}
EOF

kubectl -n fx-rates rollout status deploy/fx-rates --timeout=180s >/dev/null
kubectl -n cross-border rollout status deploy/intl-checkout --timeout=180s >/dev/null
kubectl -n seller-tools rollout status deploy/marketplace-sync --timeout=180s >/dev/null
sleep 70
kubectl -n fx-rates patch configmap fx-quotas --type=merge -p '{"data":{"quotas.conf":"# requests per minute per x-client-id\nintl-checkout = 600\nmarketplace-sync = 600\nstatements = 120\npartner-portal = 300\n"}}' >/dev/null
for _ in $(seq 40); do
  kubectl -n fx-rates logs deploy/fx-rates --tail=-1 | grep -c 'quota config reloaded' >/dev/null && break
  sleep 5
done
sleep 60
kubectl -n cross-border patch deploy intl-checkout --type=json -p "[
 {\"op\":\"replace\",\"path\":\"/spec/template/spec/containers/0/command/2\",\"value\":\"$(sed 's/"/\\"/g' <<<"$CHECKOUT_NEW")\"},
 {\"op\":\"replace\",\"path\":\"/spec/template/spec/containers/0/env/0/value\",\"value\":\"2.9.0\"},
 {\"op\":\"add\",\"path\":\"/metadata/annotations/kubernetes.io~1change-cause\",\"value\":\"2.9.0: per-locale price rounding\"}]" >/dev/null
kubectl -n cross-border rollout status deploy/intl-checkout --timeout=180s >/dev/null
echo "injected ho5-fx-quota"

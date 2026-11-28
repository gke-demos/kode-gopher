/*
Copyright 2026 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Offline SDK smoke snippet: bundled github.com/gke-demos/kode-gopher/sdk/gkeutil
// helpers (ScrubPod, ScrubPodList, ClusterLogs, NewDrainer, RESTConfigFromCluster).
package main

import (
	"fmt"
	"os"
	"time"

	"cloud.google.com/go/container/apiv1/containerpb"
	"github.com/gke-demos/kode-gopher/sdk/gkeutil"
	"golang.org/x/oauth2"
	"google.golang.org/protobuf/proto"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func main() {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "api-7f9d",
			Namespace: "prod",
			Annotations: map[string]string{
				"kubectl.kubernetes.io/last-applied-configuration": `{"secret":"redact-me"}`,
				"app.example.com/version":                          "v2",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: "server",
					Env: []corev1.EnvVar{
						{Name: "PORT", Value: "8080"},
						{Name: "DB_PASSWORD", Value: "hunter2"},
					},
				},
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: "server", Ready: false, RestartCount: 4},
			},
		},
	}

	scrubbed := gkeutil.ScrubPod(pod)
	summaries := gkeutil.ScrubPodList(&corev1.PodList{Items: []corev1.Pod{*pod}}, true)

	drainer := gkeutil.NewDrainer()
	t0 := time.Date(2026, 11, 28, 10, 0, 1, 0, time.UTC)
	drainer.Add("api-1", t0, "pod api-1 failed connecting to 10.0.0.1:5432")
	drainer.Add("api-2", t0.Add(time.Second), "pod api-2 failed connecting to 10.0.0.2:5432")
	drainer.Add("api-1", t0.Add(2*time.Second), "readiness probe succeeded")
	clusters := drainer.Clusters(5)

	cluster := &containerpb.Cluster{
		Name: "gke-dns-test",
		ControlPlaneEndpointsConfig: &containerpb.ControlPlaneEndpointsConfig{
			DnsEndpointConfig: &containerpb.ControlPlaneEndpointsConfig_DNSEndpointConfig{
				Endpoint:              "gke-abc123.us-central1.gke.goog",
				AllowExternalTraffic:  proto.Bool(true),
				EnableK8STokensViaDns: proto.Bool(false),
			},
		},
	}
	ts := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "offline-dummy"})
	cfg, usedDNS, err := gkeutil.RESTConfigFromCluster(cluster, ts)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	fmt.Printf("port=%s password=%s abnormal=%d drain_clusters=%d top_count=%d dns=%v host=%s\n",
		scrubbed.Spec.Containers[0].Env[0].Value,
		scrubbed.Spec.Containers[0].Env[1].Value,
		len(summaries),
		len(clusters),
		clusters[0].Count,
		usedDNS,
		cfg.Host,
	)
}

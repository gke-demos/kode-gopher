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

// Offline SDK smoke snippet: k8s.io/api/core/v1 + k8s.io/apimachinery/pkg/apis/meta/v1
// struct construction and JSON round-trip serialization.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func main() {
	created := metav1.NewTime(time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC))
	podList := corev1.PodList{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PodList"},
		Items: []corev1.Pod{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "frontend-0",
					Namespace:         "shop",
					Labels:            map[string]string{"app": "frontend", "tier": "web"},
					CreationTimestamp: created,
				},
				Spec: corev1.PodSpec{
					NodeName: "gke-node-1",
					Containers: []corev1.Container{
						{
							Name:  "web",
							Image: "gcr.io/demo/frontend:1.2.3",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("250m"),
									corev1.ResourceMemory: resource.MustParse("256Mi"),
								},
							},
						},
					},
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					ContainerStatuses: []corev1.ContainerStatus{
						{Name: "web", Ready: true, RestartCount: 0},
					},
				},
			},
		},
	}

	b, err := json.Marshal(podList)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	var round corev1.PodList
	if err := json.Unmarshal(b, &round); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	p := round.Items[0]
	fmt.Printf("kind=%s count=%d pod=%s/%s phase=%s cpu=%s mem=%s ready=%v\n",
		round.Kind,
		len(round.Items),
		p.Namespace,
		p.Name,
		p.Status.Phase,
		p.Spec.Containers[0].Resources.Requests.Cpu().String(),
		p.Spec.Containers[0].Resources.Requests.Memory().String(),
		p.Status.ContainerStatuses[0].Ready,
	)
}

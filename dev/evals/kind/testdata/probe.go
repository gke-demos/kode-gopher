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

// probe.go: run by up.sh through `kode-gopher exec`, as an agent's
// snippet would run. It reports who a sandbox authenticates as and what
// that identity may do; up.sh refuses a cluster where the answer isn't
// the read-only eval reader. SelfSubjectReview and
// SelfSubjectAccessReview need nothing beyond system:basic-user. It also
// checks the sandbox can't reach the GCE metadata server: on a GCE host
// (a Cloud Workstation) kind pods could otherwise get the host's service
// account token, and Google client libraries use it unasked.
package snippet

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	authnv1 "k8s.io/api/authentication/v1"
	authzv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

func run(ctx context.Context) (any, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, err
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	who, err := cs.AuthenticationV1().SelfSubjectReviews().Create(ctx, &authnv1.SelfSubjectReview{}, metav1.CreateOptions{})
	if err != nil {
		return nil, err
	}
	// A failed review is an error, never a "false": up.sh reads false as
	// "denied".
	var reviewErr error
	can := func(verb, ns, res, sub string) bool {
		r, err := cs.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, &authzv1.SelfSubjectAccessReview{
			Spec: authzv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &authzv1.ResourceAttributes{
				Verb: verb, Namespace: ns, Resource: res, Subresource: sub}}}, metav1.CreateOptions{})
		if err != nil {
			reviewErr = errors.Join(reviewErr, fmt.Errorf("review %s %s/%s: %w", verb, res, sub, err))
			return false
		}
		return r.Status.Allowed
	}
	nodes, err := cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	out := map[string]any{
		"metadata":    reachable(ctx, "http://169.254.169.254/computeMetadata/v1/"),
		"user":        who.Status.UserInfo.Username,
		"nodes":       len(nodes.Items),
		"pod_logs":    can("get", "kube-system", "pods", "log"),
		"get_secrets": can("get", "kube-system", "secrets", ""),
		"delete_pods": can("delete", "kube-system", "pods", ""),
		"exec":        can("create", "kube-system", "pods", "exec"),
	}
	if reviewErr != nil {
		return nil, reviewErr
	}
	return out, nil
}

// reachable reports whether any HTTP response comes back from url.
func reachable(ctx context.Context, url string) bool {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false
	}
	req.Header.Set("Metadata-Flavor", "Google")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return true
}

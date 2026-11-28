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

// Offline SDK smoke snippet: containerpb protobuf construction + protojson
// marshal/unmarshal fidelity.
package main

import (
	"encoding/json"
	"fmt"
	"os"

	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/protobuf/encoding/protojson"
)

func main() {
	cluster := &containerpb.Cluster{
		Name:                 "gke-prod-us-central1",
		Location:             "us-central1",
		CurrentMasterVersion: "1.36.4-gke.1000",
		Status:               containerpb.Cluster_RUNNING,
		ResourceLabels:       map[string]string{"env": "prod", "team": "platform"},
		IpAllocationPolicy:   &containerpb.IPAllocationPolicy{UseIpAliases: true, ClusterIpv4CidrBlock: "10.4.0.0/14"},
		Autopilot:            &containerpb.Autopilot{Enabled: true},
		NodePools: []*containerpb.NodePool{
			{Name: "default-pool", InitialNodeCount: 3, Status: containerpb.NodePool_RUNNING},
			{Name: "gpu-pool", InitialNodeCount: 1, Status: containerpb.NodePool_RUNNING},
		},
	}

	raw, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(cluster)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	var decoded containerpb.Cluster
	if err := protojson.Unmarshal(raw, &decoded); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	// Normalize JSON key ordering via encoding/json for deterministic oracle diff.
	var canonical map[string]any
	if err := json.Unmarshal(raw, &canonical); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	norm, err := json.Marshal(canonical)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	fmt.Printf("name=%s location=%s status=%s autopilot=%v pools=%d cidr=%s\n",
		decoded.GetName(),
		decoded.GetLocation(),
		decoded.GetStatus().String(),
		decoded.GetAutopilot().GetEnabled(),
		len(decoded.GetNodePools()),
		decoded.GetIpAllocationPolicy().GetClusterIpv4CidrBlock(),
	)
	fmt.Println(string(norm))
}

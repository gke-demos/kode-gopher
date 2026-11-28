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

// Offline SDK smoke snippet: google.golang.org/api/option + transport/http
// against an in-process httptest.NewServer mock API endpoint.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"

	"google.golang.org/api/option"
	htransport "google.golang.org/api/transport/http"
)

type bucketList struct {
	Items []struct {
		Name     string `json:"name"`
		Location string `json:"location"`
	} `json:"items"`
}

func main() {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/storage/v1/b" || r.Header.Get("X-Goog-User-Project") != "demo-project" {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"items":[{"name":"logs-archive","location":"US"},{"name":"ml-datasets","location":"US-CENTRAL1"}]}`))
	}))
	defer srv.Close()

	ctx := context.Background()
	hc, endpoint, err := htransport.NewClient(
		ctx,
		option.WithHTTPClient(srv.Client()),
		option.WithoutAuthentication(),
		option.WithEndpoint(srv.URL),
	)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/storage/v1/b", nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	req.Header.Set("X-Goog-User-Project", "demo-project")

	resp, err := hc.Do(req)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer resp.Body.Close()

	var out bucketList
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	for _, b := range out.Items {
		fmt.Printf("%s:%s\n", b.Name, b.Location)
	}
}

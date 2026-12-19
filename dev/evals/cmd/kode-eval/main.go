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

// kode-eval runs eval scenarios through agents against kode-gopher's
// MCP server, captures every tool call into a JSONL corpus, grades the
// answers, and analyzes the corpus. See dev/evals/README.md.
//
//	kode-eval list    [--scenarios dir] [--set k8s|gcp]
//	kode-eval run     [flags]               run scenarios, write a corpus
//	kode-eval analyze [--format md|json] <corpus dir>...
//	kode-eval tap     --log file -- <mcp server command...>
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
)

func main() { os.Exit(realMain()) }

func realMain() int {
	if len(os.Args) < 2 {
		usage()
		return 2
	}
	if os.Args[1] == "tap" {
		// The tap forwards signals to its child itself.
		return cmdTap(os.Args[2:])
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var err error
	switch os.Args[1] {
	case "list":
		err = cmdList(os.Args[2:])
	case "run":
		err = cmdRun(ctx, os.Args[2:])
	case "analyze":
		err = cmdAnalyze(os.Args[2:])
	case "-h", "--help", "help":
		usage()
		return 0
	default:
		usage()
		return 2
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "kode-eval:", err)
		return 1
	}
	return 0
}

func usage() {
	fmt.Fprint(os.Stderr, `usage: kode-eval <command> [flags]

  list      list scenarios
  run       run scenarios through agents against kode-gopher and write a corpus
  analyze   report imports, repeated code, failures and gkeutil use from corpora
  tap       proxy a stdio MCP server, recording every tool call (run uses this)

kode-eval <command> -h for flags. See dev/evals/README.md.
`)
}

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/buildwright/agentic-terminal/internal/git"
)

// file_history.go wires the M9 time-travel surface into the `agentic` CLI.
//
//	agentic file-history <path>   per-file timeline: per-agent checkpoint
//	                              snapshots + the bus events that touched the
//	                              path (GET /file-history?path=)
//
// Talk-to-the-coordinator (HTTP), read-only — it never touches a ref or the bus
// log. A path no agent touched is reported absent across every checkpoint with
// an empty timeline (exit 0), so a script can detect "no history" from stdout.
// Requires git isolation on the coordinator (400 otherwise).

// fileHistoryRespJSON mirrors the coordinator FileHistory payload (subset the
// CLI prints). Snapshots use the git layer's struct so the JSON tags + read-only
// contract stay in lockstep with the coordinator.
type fileHistoryRespJSON struct {
	Path      string             `json:"path"`
	Snapshots []git.FileSnapshot `json:"snapshots"`
	Events    []busEventJSON     `json:"events"`
	Error     string             `json:"error"`
}

// busEventJSON mirrors coordinator.BusEvent (subset the CLI prints).
type busEventJSON struct {
	TS      int64  `json:"ts"`
	Type    string `json:"type"`
	AgentID string `json:"agent_id,omitempty"`
	Vendor  string `json:"vendor,omitempty"`
	Path    string `json:"path,omitempty"`
	Holder  string `json:"holder,omitempty"`
	Detail  string `json:"detail,omitempty"`
}

func fileHistoryCmd(addr string, args []string) {
	addr, args = extractAddrFlag(addr, args)
	var pos []string
	for _, a := range args {
		switch a {
		case "-h", "--help":
			fmt.Fprintln(os.Stderr, "usage: agentic file-history <path> [--addr <host:port>]")
			os.Exit(0)
		default:
			if strings.HasPrefix(a, "--") {
				fmt.Fprintf(os.Stderr, "file-history: unknown flag %q\n", a)
				os.Exit(2)
			}
			pos = append(pos, a)
		}
	}
	if len(pos) < 1 {
		fmt.Fprintln(os.Stderr, "usage: agentic file-history <path>")
		os.Exit(2)
	}
	path := pos[0]

	if err := healthCheck(addr); err != nil {
		fmt.Fprintf(os.Stderr, "coordinator unreachable at %s: %v\n", addr, err)
		os.Exit(1)
	}

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get("http://" + addr + "/file-history?path=" + url.QueryEscape(path))
	if err != nil {
		fmt.Fprintf(os.Stderr, "file-history: %v\n", err)
		os.Exit(1)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var fh fileHistoryRespJSON
	_ = json.Unmarshal(raw, &fh)
	if resp.StatusCode >= 300 {
		msg := fh.Error
		if msg == "" {
			msg = string(raw)
		}
		fmt.Fprintf(os.Stderr, "file-history failed (%d): %s\n", resp.StatusCode, msg)
		os.Exit(1)
	}
	printFileHistory(fh)
}

// printFileHistory renders the per-file timeline for the operator: the canonical
// path, a per-agent snapshot table (who holds the file at their last checkpoint
// + its blob), then the chronological bus-event timeline.
func printFileHistory(fh fileHistoryRespJSON) {
	fmt.Printf("file history: %s\n", fh.Path)

	if len(fh.Snapshots) == 0 {
		fmt.Println("  no checkpoints — nothing to time-travel yet")
	} else {
		fmt.Printf("  snapshots (%d agents):\n", len(fh.Snapshots))
		for _, s := range fh.Snapshots {
			mark := "✗"
			blob := "-"
			if s.Present {
				mark = "✓"
				if s.BlobSHA != "" {
					blob = shortSHA(s.BlobSHA)
				}
			}
			fmt.Printf("    %s %-14s checkpoint %s  blob %s\n",
				mark, shortID(s.AgentID), shortSHA(s.Checkpoint), blob)
		}
	}

	if len(fh.Events) == 0 {
		fmt.Println("  no bus events for this path")
		return
	}
	fmt.Printf("  timeline (%d events):\n", len(fh.Events))
	for _, ev := range fh.Events {
		parts := []string{pad(ev.Type, 13), shortID(ev.AgentID)}
		if ev.Holder != "" {
			parts = append(parts, "held by "+shortID(ev.Holder))
		}
		if ev.Detail != "" {
			parts = append(parts, ev.Detail)
		}
		fmt.Printf("    %s\n", strings.Join(parts, "  "))
	}
}

// shortID trims a fleet agent_id (agent_<12hex>) to its 12-char suffix for a
// narrow column; falls back to the whole id for anything that doesn't match.
func shortID(id string) string {
	const prefix = "agent_"
	if strings.HasPrefix(id, prefix) && len(id) > len(prefix)+8 {
		return id[len(prefix):]
	}
	return id
}

// pad right-pads s with spaces to width n, truncating over-long strings.
func pad(s string, n int) string {
	if len(s) >= n {
		return s[:n]
	}
	return s + strings.Repeat(" ", n-len(s))
}

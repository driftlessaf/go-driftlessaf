/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// Package replay records an agent's tool calls against live systems and
// replays them offline, so an eval case keeps the world it was graded in.
//
// Logs expire, repositories move, and fixes deploy, so a verdict that was
// right when a case was captured may be wrong a week later if its tools read
// live data. A Snapshot freezes that data: the tool definitions the agent saw
// and each call's arguments and response.
//
// # Recording
//
// Wrap the agent's tools with a Recorder while running it against live
// systems, then save what it recorded:
//
//	rec := replay.NewRecorder[*Response]()
//	// pass rec.Wrap wherever the agent accepts a tool-map wrapper
//	...
//	err := rec.Snapshot().Save("case.snapshot.yaml")
//
// # Replaying
//
// In the eval, serve the snapshot in place of the live tools:
//
//	snap, err := replay.Load("case.snapshot.yaml")
//	player := replay.NewPlayer[*Response](snap)
//	// pass player.Tools wherever the agent accepts a tool-map wrapper
//
// A call replays the recorded call to the same tool with the same arguments,
// where an offset of 0 equals no offset. Repeated identical calls replay in
// recorded order, then the last answers again. Failing an exact match, a
// recorded call that differs only in size arguments (limit, page_size) or in
// arguments declared with OptionalArgs (typically ones with a default)
// answers, and the response is flagged as approximate. A different offset or
// page reads different content, so it never matches. Any other difference,
// such as a filter one call sets and the other does not, is a miss: the model
// gets an error it can read, and Player.Misses lists the call. Misses are a
// fixture coverage gap, not an agent failure; CoverageEval turns them into an
// eval score. The per-run "reasoning" argument is ignored, and replayed calls
// are recorded on the agent trace, so tool-call scorers count them like live
// calls.
//
// Tools whose data comes with the case, such as a query's rows, can run live
// in both modes: pass Exclude to NewRecorder and Live to NewPlayer. A live tool
// is served unchanged, so it should record itself on the trace, as a live
// handler usually does.
//
// Snapshot.Merge combines several recorded runs of one case to cover the
// different paths an agent takes.
//
// A Player offers the model only tools with a definition, so a snapshot
// without definitions lists its tools in Player.Misses.
//
// # What a Snapshot Holds
//
// A snapshot holds each call's raw arguments and the tool's whole response,
// such as log entries or file contents. Decide where it may live, for example
// whether it can be committed under testdata, before saving one.
//
// Pass Redact to NewRecorder to remove or replace secrets and personal data
// in a call's arguments and response before the Recorder stores the call, so
// they never reach a snapshot. A replayed call still sends a deleted
// argument, so declare it with OptionalArgs to let the call match:
//
//	rec := replay.NewRecorder[*Response](replay.Redact(func(c replay.Call) replay.Call {
//		if c.Tool == "read_logs" {
//			delete(c.Args, "token")
//		}
//		return c
//	}))
//	...
//	player := replay.NewPlayer[*Response](snap, replay.OptionalArgs("read_logs", "token"))
//
// A tool whose toolcall.Definition declares a LogPolicy keeps its definition
// and policy but none of its calls, so replaying it shows up as misses, and
// the replay withholds the arguments the policy does.
//
// # Thread Safety
//
// Recorder and Player are safe for concurrent use by multiple goroutines, so
// executors that run tool calls in parallel can use them.
package replay

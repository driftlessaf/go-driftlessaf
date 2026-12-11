/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package conformance

import (
	"testing"
	"time"
)

// TestContentionTracker checks the tracker behind TestContention on its own,
// since a backend passing the suite shows nothing about checks that stopped
// firing.
func TestContentionTracker(t *testing.T) {
	t.Run("a start while another claimer holds the key is an overlap", func(t *testing.T) {
		tr := newContentionTracker([]string{"k"})
		tr.start("a", "k")
		tr.start("b", "k")
		if got := len(tr.overlaps); got != 1 {
			t.Errorf("overlaps: got = %d, want = 1", got)
		}
	})

	t.Run("a start after the holder released the key is not an overlap", func(t *testing.T) {
		tr := newContentionTracker([]string{"k"})
		tr.start("a", "k")
		tr.release("a", "k")
		tr.start("b", "k")
		if got := len(tr.overlaps); got != 0 {
			t.Errorf("overlaps: got = %d, want = 0", got)
		}
	})

	t.Run("an enqueue while running stays pending until the next start", func(t *testing.T) {
		tr := newContentionTracker([]string{"k"})
		tr.start("a", "k")
		tr.enqueued("k")
		if !tr.keys["k"].pending {
			t.Error("pending after the enqueue: got = false, want = true")
		}
		tr.release("a", "k")
		tr.start("b", "k")
		if tr.keys["k"].pending {
			t.Error("pending after the next start: got = true, want = false")
		}
	})

	for _, tc := range []struct {
		name       string
		claimer    string
		listedLate bool
		wantTried  bool
	}{{
		name:       "a rival's loss from a later listing contests the key",
		claimer:    "b",
		listedLate: true,
		wantTried:  true,
	}, {
		name:    "a rival's loss from an earlier listing does not",
		claimer: "b",
	}, {
		name:       "the holder's own loss does not",
		claimer:    "a",
		listedLate: true,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			tr := newContentionTracker([]string{"k"})
			listed := time.Now()
			tr.start("a", "k")
			tried := tr.enqueued("k")
			if tc.listedLate {
				listed = tr.keys["k"].followUp.Add(time.Nanosecond)
			}
			tr.contested(tc.claimer, "k", listed)
			select {
			case <-tried:
				if !tc.wantTried {
					t.Error("tried: got = closed, want = open")
				}
			default:
				if tc.wantTried {
					t.Error("tried: got = open, want = closed")
				}
			}
		})
	}
}

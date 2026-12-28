/*
Copyright 2026 The K8squad Authors.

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

package rundrive

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/K8squad/K8squad/api/v1alpha1"
)

// ---------------------------------------------------------------------------
// ISI-7499 C5 (plan §7): chaos test — four party (discussion-class) runs plus
// one issue (board-class) run contend for a SINGLE-slot BYO endpoint. This is
// the acceptance for the composed D2 (class > priority > FIFO admission) and
// D4 (non-preemption) contract under the shape that produced the 16:20Z party
// batch wedge: many runs, one slot.
//
// The admission primitive under test is the real EndpointGate (ISI-7499 C3),
// keyed by the production runPriorityKey derivation off real Run CRs — the
// same facts (class label, priority annotation, wait-start) the operator reads
// in prod, so the test cannot drift from the live key.
//
// Pass criteria (all three issue ACs):
//   1. Ordered completion: the issue run drains first; the four party runs
//      follow in wait-start FIFO order. All five complete — zero terminal
//      failures (ordered queue degradation, not loss).
//   2. No queued↔working flap (D6): each run's projected roster state advances
//      queued* → working → done and NEVER regresses working → queued. The
//      projection mirrors the WaitingForEndpointSlot condition the driver
//      stamps (holder ⇒ working, waiter ⇒ queued) — D6's input.
//   3. Restart mid-queue preserves order AND the holder (see the second test).
// ---------------------------------------------------------------------------

const partyEndpoint = "https://api.deepseek.com/v1"

// partyRun builds a Run CR carrying the durable facts runPriorityKey reads:
// the work-item-source label (discussion → ClassDiscussion; unset → ClassIssue)
// and a creationTimestamp that seeds the FIFO wait-start. No priority
// annotation is stamped, so every run shares UnsetPriority and the only
// discriminators are class then wait-start — exactly the party-batch shape.
func partyRun(name, uid, source string, createdAt time.Time) *api.Run {
	r := newTestRun(uid, "wi-"+name)
	r.Name = name
	r.CreationTimestamp = metav1.NewTime(createdAt)
	if source != "" {
		r.Labels = map[string]string{api.LabelWorkItemSource: source}
	}
	return r
}

// rosterState projects a run's queued/working/done roster view off the gate,
// the same signal the driver surfaces as the WaitingForEndpointSlot condition
// (D6): a slot holder reads "working", a queued waiter reads "queued", and a
// run the gate no longer tracks (released after a completed hold) reads "done".
func rosterState(g *EndpointGate, ep, runID string, completed map[string]bool) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, held := g.holders[ep][runID]; held {
		return "working"
	}
	if _, queued := g.waiters[ep][runID]; queued {
		return "queued"
	}
	if completed[runID] {
		return "done"
	}
	return "absent"
}

// TestPartyBatchIssueDrainsFirstNoFlap is C5 AC1+AC2: four party runs and one
// issue run contend for one slot; the issue drains first, all five complete in
// (class, FIFO) order, and no run's projected roster state ever regresses from
// working back to queued.
func TestPartyBatchIssueDrainsFirstNoFlap(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	// Four party runs minted earliest (they arrived first, in FIFO order), the
	// issue run minted LAST — so "issue first" can only come from class rank,
	// never from arrival order. This is the adversarial shape: the issue is the
	// latest arrival yet must still win.
	runs := []*api.Run{
		partyRun("party-1", "a0000000-0000-0000-0000-000000000001", workItemSourceDiscussion, base.Add(1*time.Second)),
		partyRun("party-2", "a0000000-0000-0000-0000-000000000002", workItemSourceDiscussion, base.Add(2*time.Second)),
		partyRun("party-3", "a0000000-0000-0000-0000-000000000003", workItemSourceDiscussion, base.Add(3*time.Second)),
		partyRun("party-4", "a0000000-0000-0000-0000-000000000004", workItemSourceDiscussion, base.Add(4*time.Second)),
		partyRun("issue-1", "b0000000-0000-0000-0000-000000000001", "board", base.Add(10*time.Second)),
	}
	wantOrder := []string{"issue-1", "party-1", "party-2", "party-3", "party-4"}

	gate := NewEndpointGate(1)

	// --- Batch-mint instant: five runs contend for one free slot -------------
	// Model the single operator pass that sees all five pending Runs before it
	// admits any: a transient barrier holds the slot while every run registers
	// as a waiter, so no lone first-caller short-circuits the priority
	// admission on the momentarily-empty gate. Releasing the barrier hands the
	// slot to the best-keyed waiter — this is the simultaneous contention the
	// issue's "complete first" guarantee is about. Without it an in-process
	// gate would grant the free slot to whichever reconcile happened to land
	// first, which is the race the priority queue exists to override.
	const barrier = "batch-mint-barrier"
	if _, ok := gate.Acquire(partyEndpoint, barrier, 1, PriorityKey{Class: ClassIssue, Priority: -1, WaitSince: base}); !ok {
		t.Fatal("barrier must take the free slot to serialize the batch registration")
	}
	keys := map[string]PriorityKey{}
	for _, r := range runs {
		k := runPriorityKey(r)
		keys[string(r.UID)] = k
		if _, ok := gate.Acquire(partyEndpoint, string(r.UID), 1, k); ok {
			t.Fatalf("%s must queue behind the held barrier, not take the slot", r.Name)
		}
	}
	gate.ReleaseByRun(barrier)

	// uidByName / nameByUID for legible assertions.
	nameByUID := map[string]string{}
	for _, r := range runs {
		nameByUID[string(r.UID)] = r.Name
	}

	// Per-run projected-state timeline, seeded with the post-registration view
	// (every run is queued; none working yet).
	completed := map[string]bool{}
	timeline := map[string][]string{}
	snapshot := func() {
		for _, r := range runs {
			uid := string(r.UID)
			s := rosterState(gate, partyEndpoint, uid, completed)
			tl := timeline[uid]
			if len(tl) == 0 || tl[len(tl)-1] != s {
				timeline[uid] = append(tl, s) // collapse repeats; only transitions matter
			}
		}
	}
	snapshot()

	// --- Ordered drain: one slot, admit → complete → re-poll ----------------
	var completionOrder []string
	for len(completed) < len(runs) {
		// Every not-yet-complete, not-holding run re-polls (requeue). None may
		// be admitted ahead of the rightful front waiter; exactly the front
		// waiter is admitted.
		front := gate.frontWaiter(partyEndpoint)
		if front == "" {
			t.Fatalf("drain stalled with %d runs still queued and no front waiter", len(runs)-len(completed))
		}
		for _, r := range runs {
			uid := string(r.UID)
			if completed[uid] {
				continue
			}
			_, ok := gate.Acquire(partyEndpoint, uid, 1, keys[uid])
			if uid == front && !ok {
				t.Fatalf("front waiter %s must be admitted to the free slot", nameByUID[uid])
			}
			if uid != front && ok {
				t.Fatalf("%s was admitted ahead of the front waiter %s (class/FIFO violated)",
					nameByUID[uid], nameByUID[front])
			}
		}
		snapshot()
		// The admitted run drives to Succeeded and releases its slot — modelled
		// as a clean terminal release (never a FailEnter): zero terminal
		// failures is the AC. Record completion order.
		completionOrder = append(completionOrder, nameByUID[front])
		completed[front] = true
		gate.ReleaseByRun(front)
		snapshot()
	}

	// AC1: ordered completion (issue first, then party FIFO) and 5/5 success.
	if len(completionOrder) != len(wantOrder) {
		t.Fatalf("expected all %d runs to complete, got %d: %v", len(wantOrder), len(completionOrder), completionOrder)
	}
	for i := range wantOrder {
		if completionOrder[i] != wantOrder[i] {
			t.Fatalf("completion order = %v, want %v (issue drains first, then party FIFO)", completionOrder, wantOrder)
		}
	}

	// AC2: no queued↔working flap. Each run's projected state must advance
	// queued* → working → done and NEVER regress working → queued (D6).
	for _, r := range runs {
		tl := timeline[string(r.UID)]
		seenWorking := false
		for _, s := range tl {
			switch s {
			case "working":
				seenWorking = true
			case "queued":
				if seenWorking {
					t.Fatalf("%s roster state flapped working→queued: %v (D6 oscillation)", r.Name, tl)
				}
			}
		}
		if !seenWorking {
			t.Fatalf("%s never reached working — it must hold the slot exactly once: %v", r.Name, tl)
		}
		if tl[len(tl)-1] != "done" {
			t.Fatalf("%s final roster state = %q, want done: %v", r.Name, tl[len(tl)-1], tl)
		}
	}
}

// TestPartyBatchRestartMidQueuePreservesOrderAndHolder is C5 AC3: a leader
// restart mid-queue empties the in-process gate. The issue run holding the
// slot must KEEP it on reattach (the holder is preserved, never re-queued
// behind the party runs), and the party waiters must re-drain in their
// original wait-start FIFO order even if they re-register in reverse (post-roll
// reconcile order is nondeterministic). The durable runPriorityKey rebuilds
// the queue from the CRs, not from in-process arrival order.
func TestPartyBatchRestartMidQueuePreservesOrderAndHolder(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	issue := partyRun("issue-1", "b0000000-0000-0000-0000-000000000001", "board", base.Add(10*time.Second))
	party := []*api.Run{
		partyRun("party-1", "a0000000-0000-0000-0000-000000000001", workItemSourceDiscussion, base.Add(1*time.Second)),
		partyRun("party-2", "a0000000-0000-0000-0000-000000000002", workItemSourceDiscussion, base.Add(2*time.Second)),
		partyRun("party-3", "a0000000-0000-0000-0000-000000000003", workItemSourceDiscussion, base.Add(3*time.Second)),
		partyRun("party-4", "a0000000-0000-0000-0000-000000000004", workItemSourceDiscussion, base.Add(4*time.Second)),
	}
	key := func(r *api.Run) PriorityKey { return runPriorityKey(r) }

	// Pre-restart: the issue holds the slot, all four party runs queue behind it.
	g := NewEndpointGate(1)
	if _, ok := g.Acquire(partyEndpoint, string(issue.UID), 1, key(issue)); !ok {
		t.Fatal("issue run must take the free slot")
	}
	for _, p := range party {
		if _, ok := g.Acquire(partyEndpoint, string(p.UID), 1, key(p)); ok {
			t.Fatalf("%s must queue behind the issue holder", p.Name)
		}
	}
	if front := nameByUIDParty(g.frontWaiter(partyEndpoint), party); front != "party-1" {
		t.Fatalf("pre-restart FIFO front must be party-1, got %q", front)
	}

	// --- Operator restart: brand-new empty gate -----------------------------
	// The holder's unsettled lap reattaches first (ahead of the waiters' re-poll
	// timers), so the issue re-takes ITS slot — the holder is preserved, never
	// demoted behind the party queue. The waiters then re-register in REVERSE.
	g = NewEndpointGate(1)
	if _, ok := g.Acquire(partyEndpoint, string(issue.UID), 1, key(issue)); !ok {
		t.Fatal("issue holder must re-take its slot after restart (reattach, holder preserved)")
	}
	for i := len(party) - 1; i >= 0; i-- {
		if _, ok := g.Acquire(partyEndpoint, string(party[i].UID), 1, key(party[i])); ok {
			t.Fatalf("%s must re-queue after restart (issue still holds)", party[i].Name)
		}
	}

	// The issue completes and releases. Despite party-4 re-registering first
	// post-restart, the queue drains party-1..4 in the original wait-start
	// order — order reconstructed from the durable CR keys, not arrival order.
	g.ReleaseByRun(string(issue.UID))
	drained := map[string]bool{}
	for _, want := range party {
		// Every STILL-QUEUED run polls (a drained run is gone, it does not
		// re-poll); none may jump ahead of the front.
		front := g.frontWaiter(partyEndpoint)
		if nm := nameByUIDParty(front, party); nm != want.Name {
			t.Fatalf("post-restart drain: front = %q, want %s (FIFO order lost across restart)", nm, want.Name)
		}
		for _, p := range party {
			if p.Name == want.Name || drained[string(p.UID)] {
				continue
			}
			if _, ok := g.Acquire(partyEndpoint, string(p.UID), 1, key(p)); ok {
				t.Fatalf("%s jumped ahead of the front %s after restart", p.Name, want.Name)
			}
		}
		if _, ok := g.Acquire(partyEndpoint, string(want.UID), 1, key(want)); !ok {
			t.Fatalf("%s must be admitted as the front of the restored queue", want.Name)
		}
		g.ReleaseByRun(string(want.UID))
		drained[string(want.UID)] = true
	}
}

// nameByUIDParty maps a party run uid back to its name for legible failures,
// returning the raw uid when it is not one of the party runs.
func nameByUIDParty(uid string, party []*api.Run) string {
	for _, p := range party {
		if string(p.UID) == uid {
			return p.Name
		}
	}
	return uid
}

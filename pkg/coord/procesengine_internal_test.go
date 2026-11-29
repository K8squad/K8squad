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

package coord

import "testing"

// nextStageIndex is the engine's pure decision core: which stage did the
// finishing agent just complete. A role may own several stages — they
// complete in process order — and a duplicate completion of an already
// marked stage is NOT a new advance.
func TestNextStageIndex(t *testing.T) {
	stages := []ProcessStagePlan{
		{Stage: "code", Agent: "ic-dev"},
		{Stage: "review", Agent: "ic-rev"},
		{Stage: "test", Agent: "ic-qa"},
	}
	cases := []struct {
		name   string
		stages []ProcessStagePlan
		agent  string
		marked map[string]bool
		wantI  int
		wantO  bool
	}{
		{"first stage completes", stages, "ic-dev", nil, 0, true},
		{"middle stage completes", stages, "ic-rev", map[string]bool{"code": true}, 1, true},
		{"last stage completes", stages, "ic-qa", map[string]bool{"code": true, "review": true}, 2, true},
		{"duplicate completion is not new", stages, "ic-dev", map[string]bool{"code": true}, -1, true},
		{"out of band agent", stages, "ic-ops", nil, -1, false},
		{"role owns two stages in order", []ProcessStagePlan{
			{Stage: "code", Agent: "ic-dev"},
			{Stage: "rework", Agent: "ic-dev"},
		}, "ic-dev", map[string]bool{"code": true}, 1, true},
		{"role owns two stages all marked", []ProcessStagePlan{
			{Stage: "code", Agent: "ic-dev"},
			{Stage: "rework", Agent: "ic-dev"},
		}, "ic-dev", map[string]bool{"code": true, "rework": true}, -1, true},
		{"empty plan", nil, "ic-dev", nil, -1, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotI, gotO := nextStageIndex(tc.stages, tc.agent, tc.marked)
			if gotI != tc.wantI || gotO != tc.wantO {
				t.Fatalf("nextStageIndex(%+v, %s, %v) = (%d, %v), want (%d, %v)",
					tc.stages, tc.agent, tc.marked, gotI, gotO, tc.wantI, tc.wantO)
			}
		})
	}
}

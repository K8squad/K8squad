// Guard test for the ADR-0038 S1 agent ticket-filing flag (ISI-8712, parent
// ISI-8708): dark by default — the env must NOT render unless the values key
// is explicitly enabled — and rendered as KSQUAD_DISCUSSION_AGENT_FILING=1 on
// the apiserver Deployment when it is. Mirrors the nats_wiring_test.go lane
// (same render helper, same skip-with-reason convention for a missing helm
// binary, same storageClassName the bundled JetStream plane demands).
package helm

import (
	"strings"
	"testing"
)

func TestDiscussionAgentFilingDarkByDefault(t *testing.T) {
	out, err := render(t, "--set", "controlPlane.nats.persistence.storageClassName=nfs-csi")
	if err != nil {
		t.Fatalf("render failed: %v\n%s", err, out)
	}
	if strings.Contains(out, "KSQUAD_DISCUSSION_AGENT_FILING") {
		t.Errorf("agent filing env must NOT render by default (ADR-0038 D5 dark default), found it in the render")
	}
}

func TestDiscussionAgentFilingRenderedWhenEnabled(t *testing.T) {
	out, err := render(t,
		"--set", "controlPlane.nats.persistence.storageClassName=nfs-csi",
		"--set", "controlPlane.apiserver.discussion.agentFiling.enabled=true")
	if err != nil {
		t.Fatalf("render failed: %v\n%s", err, out)
	}
	for _, want := range []string{
		"KSQUAD_DISCUSSION_AGENT_FILING",
		`value: "1"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("enabled render missing %q", want)
		}
	}
}

// Guard tests for the console Service exposure knob + Gateway LB-IP pin
// (ISI-8640). The console Service defaults to ClusterIP (reach via port-forward
// or the Gateway); controlPlane.console.service.{type,annotations} let an
// install expose it directly as a LoadBalancer and — on MetalLB — pin a
// DETERMINISTIC VIP via the metallb.io/loadBalancerIPs annotation so a service
// re-create keeps the same LAN address. The Gateway grows spec.infrastructure
// (GEP-1762) so the kgateway-generated LB Service can be pinned the same way.
//
// Renders with `helm template` and skips (never fails) when the helm binary is
// absent, matching this repo's skip-with-reason convention for tool-gated lanes.
package helm

import (
	"os/exec"
	"strings"
	"testing"
)

// renderCP renders the chart with the control plane on and NATS off, appending
// the caller's flags. Mirrors renderGW in gateway_exposure_test.go.
func renderCP(t *testing.T, args ...string) (string, error) {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm binary not on PATH; skipping chart-render guard")
	}
	base := []string{"template", "t", ".",
		"--set", "modelConfig.default.model=test-default",
		"--set", "controlPlane.enabled=true",
		"--set", "controlPlane.database.dsn=postgres://u@h/db",
		"--set", "controlPlane.nats.enabled=false"}
	out, err := exec.Command("helm", append(base, args...)...).CombinedOutput()
	return string(out), err
}

// consoleSvcBlock returns the rendered `ksquad-console` Service document.
func consoleSvcBlock(t *testing.T, out string) string {
	t.Helper()
	for _, doc := range strings.Split(out, "\n---") {
		if strings.Contains(doc, "kind: Service\n") &&
			strings.Contains(doc, "name: ksquad-console") {
			return doc
		}
	}
	t.Fatalf("no ksquad-console Service in render:\n%s", out)
	return ""
}

// Default install: the console Service stays ClusterIP with no MetalLB pin.
func TestConsoleServiceDefaultClusterIP(t *testing.T) {
	out, err := renderCP(t)
	if err != nil {
		t.Fatalf("render failed: %v\n%s", err, out)
	}
	svc := consoleSvcBlock(t, out)
	if !strings.Contains(svc, "type: ClusterIP") {
		t.Errorf("default console Service must be ClusterIP; got:\n%s", svc)
	}
	if strings.Contains(svc, "loadBalancerIPs") {
		t.Errorf("default console Service must not carry a MetalLB pin; got:\n%s", svc)
	}
}

// nil `.service` must not panic. A `helm upgrade --reuse-values` of a release
// created before ISI-8640 reuses stored values that predate the `service` key
// and does NOT merge the chart default, so the template sees a nil
// `controlPlane.console.service`. `--set-json ...=null` reproduces that in a
// render. The template must default it to a ClusterIP Service, not fail.
func TestConsoleServiceNilReuseValues(t *testing.T) {
	out, err := renderCP(t, "--set-json", "controlPlane.console.service=null")
	if err != nil {
		t.Fatalf("nil console.service must render (reuse-values guard), got error: %v\n%s", err, out)
	}
	svc := consoleSvcBlock(t, out)
	if !strings.Contains(svc, "type: ClusterIP") {
		t.Errorf("nil console.service must default to ClusterIP; got:\n%s", svc)
	}
}

// LoadBalancer + pinned annotation: both must reach the rendered Service so a
// chart upgrade can no longer silently drop the LAN exposure (the ISI-8640 RC).
func TestConsoleServiceLoadBalancerPinned(t *testing.T) {
	out, err := renderCP(t,
		"--set", "controlPlane.console.service.type=LoadBalancer",
		"--set", `controlPlane.console.service.annotations.metallb\.io/loadBalancerIPs=10.0.0.221`)
	if err != nil {
		t.Fatalf("render failed: %v\n%s", err, out)
	}
	svc := consoleSvcBlock(t, out)
	if !strings.Contains(svc, "type: LoadBalancer") {
		t.Errorf("console Service should be LoadBalancer; got:\n%s", svc)
	}
	if !strings.Contains(svc, "metallb.io/loadBalancerIPs: 10.0.0.221") {
		t.Errorf("console Service should carry the pinned MetalLB VIP; got:\n%s", svc)
	}
}

// Gateway infrastructure pin: the kgateway-generated LB Service VIP is pinned
// via spec.infrastructure.annotations (GEP-1762), persisting the main board IP.
func TestGatewayInfrastructurePin(t *testing.T) {
	out, err := renderCP(t,
		"--set", "exposure.gateway.enabled=true",
		"--set", "exposure.gateway.gatewayClassName=kgateway",
		"--set", `exposure.gateway.infrastructure.annotations.metallb\.io/loadBalancerIPs=10.0.0.219`)
	if err != nil {
		t.Fatalf("render failed: %v\n%s", err, out)
	}
	var gw string
	for _, doc := range strings.Split(out, "\n---") {
		if strings.Contains(doc, "kind: Gateway") {
			gw = doc
			break
		}
	}
	if gw == "" {
		t.Fatalf("no Gateway in render:\n%s", out)
	}
	if !strings.Contains(gw, "infrastructure:") ||
		!strings.Contains(gw, "metallb.io/loadBalancerIPs: 10.0.0.219") {
		t.Errorf("Gateway should carry spec.infrastructure with the pinned VIP; got:\n%s", gw)
	}
}

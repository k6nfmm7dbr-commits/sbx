package forward

import (
	"strings"
	"testing"
)

func TestRenderNFTCreatesGateTableBeforeDeleting(t *testing.T) {
	s := RenderNFT([]Rule{{
		ID: 7, Protocol: "tcp+udp", ListenIP: "0.0.0.0", ListenPort: 20443,
		TargetIP: "192.0.2.1", TargetPort: 20001, Enabled: true,
	}})
	add := strings.Index(s, "add table inet sbx_gate\n")
	del := strings.Index(s, "delete table inet sbx_gate\n")
	if add < 0 || del < 0 || add > del {
		t.Fatalf("sbx_gate must be created before it is deleted (add=%d del=%d)\n%s", add, del, s)
	}
}

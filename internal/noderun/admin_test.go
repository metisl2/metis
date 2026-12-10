package noderun

import (
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/metisl2/metis/protocol"
)

func TestCommittedWaitsForUnsignedHistory(t *testing.T) {
	t.Chdir("../..")
	n, _, err := openNode(t.TempDir(), "spec/genesis")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = n.Close() })
	raw, err := os.ReadFile("spec/testvectors/normal.ssz")
	if err != nil {
		t.Fatal(err)
	}
	r, err := protocol.DecodeRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	replay, err := r.ReplayInputs()
	if err != nil {
		t.Fatal(err)
	}
	if err := n.ApplyAcceptedReplay(t.Context(), &replay); err != nil {
		t.Fatal(err)
	}

	s := service{node: n, mu: n.Coordinator()}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/committed/1", nil)
	req.SetPathValue("height", "1")
	w := httptest.NewRecorder()
	s.committed(w, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("missing native witness returned %d: %s", w.Code, w.Body)
	}
	if _, err := n.History().VerifyInstalledRecord(1, raw); err != nil {
		t.Fatal("cannot authenticate an independent complete archive record", err)
	}
}

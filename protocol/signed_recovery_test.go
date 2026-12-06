package protocol_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	dynssz "github.com/pk910/dynamic-ssz"
	"github.com/pk910/dynamic-ssz/sszutils"

	"github.com/metisl2/metis/protocol"
)

type invalidRecoveryWire struct {
	SSZ, Reason string
}

func (v invalidRecoveryWire) check(t *testing.T, err error) {
	t.Helper()
	var want error
	var detail string
	switch v.Reason {
	case "truncated":
		want, detail = sszutils.ErrUnexpectedEOF, "not enough data for fixed fields"
	case "missing_selector":
		want, detail = sszutils.ErrUnexpectedEOF, "need 1 byte for union selector"
	case "offset":
		want, detail = sszutils.ErrOffset, "first offset"
	case "trailing":
		want, detail = sszutils.ErrOffset, "trailing data"
	case "unknown_selector":
		want = sszutils.ErrInvalidUnionVariant
	case "signature_limit":
		want = sszutils.ErrListTooBig
	default:
		t.Fatalf("unknown fixture failure %q", v.Reason)
	}
	if !errors.Is(err, want) || !strings.Contains(err.Error(), detail) {
		t.Fatalf("%s: got %v, want %v", v.Reason, err, want)
	}
}

func TestSignedRecoveryNoticeSSZ(t *testing.T) {
	codec := dynssz.NewDynSsz(nil)
	var vectors struct {
		Valid []struct {
			Name, Signature, SSZ, Root string
			NoticeSSZ                  string `json:"notice_ssz"`
		}
		Invalid map[string]invalidRecoveryWire
	}
	data, err := os.ReadFile("../spec/testvectors/signed_recovery_notice.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	decodeHex := func(t *testing.T, s string) []byte {
		t.Helper()
		b, err := hex.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	for _, v := range vectors.Valid {
		t.Run(v.Name, func(t *testing.T) {
			var want protocol.SignedRecoveryNotice
			if err := codec.UnmarshalSSZ(&want.Notice, decodeHex(t, v.NoticeSSZ)); err != nil {
				t.Fatal(err)
			}
			want.OriginalHeightValidatorSignature = decodeHex(t, v.Signature)
			wire := decodeHex(t, v.SSZ)
			raw, err := codec.MarshalSSZ(&want)
			if err != nil || !bytes.Equal(raw, wire) {
				t.Fatalf("encode: got %x, %v; want %x", raw, err, wire)
			}
			var got protocol.SignedRecoveryNotice
			if err := codec.UnmarshalSSZ(&got, wire); err != nil {
				t.Fatal(err)
			}
			if got.Notice != want.Notice || !bytes.Equal(got.OriginalHeightValidatorSignature, want.OriginalHeightValidatorSignature) {
				t.Fatal("decoded notice or signature differs")
			}
			root, err := codec.HashTreeRoot(&want)
			if err != nil || hex.EncodeToString(root[:]) != v.Root {
				t.Fatalf("root: got %x, %v; want %s", root, err, v.Root)
			}
		})
	}
	for name, input := range vectors.Invalid {
		t.Run(name, func(t *testing.T) {
			input.check(t, codec.UnmarshalSSZ(new(protocol.SignedRecoveryNotice), decodeHex(t, input.SSZ)))
		})
	}
	oversized := protocol.SignedRecoveryNotice{OriginalHeightValidatorSignature: make([]byte, protocol.MaxNativeSignatureBytes+1)}
	if _, err := codec.MarshalSSZ(&oversized); !errors.Is(err, sszutils.ErrListTooBig) {
		t.Errorf("oversized signature encoding: %v", err)
	}
	if _, err := codec.HashTreeRoot(&oversized); !errors.Is(err, sszutils.ErrListTooBig) {
		t.Errorf("oversized signature root: %v", err)
	}
}

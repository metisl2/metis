package protocol_test

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"testing"

	dynssz "github.com/pk910/dynamic-ssz"
	"github.com/pk910/dynamic-ssz/sszutils"

	"github.com/metisl2/metis/protocol"
)

func TestRecoveryNoticeSSZ(t *testing.T) {
	codec := dynssz.NewDynSsz(nil)
	var vectors struct {
		Valid []struct {
			Name   string
			Fields protocol.RecoveryNotice
			SSZ    string
			Root   string
		}
		Invalid map[string]string
	}
	data, err := os.ReadFile("../spec/testvectors/recovery_notice.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	for _, v := range vectors.Valid {
		t.Run(v.Name, func(t *testing.T) {
			raw, err := hex.DecodeString(v.SSZ)
			if err != nil {
				t.Fatal(err)
			}
			var notice protocol.RecoveryNotice
			if err := codec.UnmarshalSSZ(&notice, raw); err != nil {
				t.Fatal(err)
			}
			if notice != v.Fields {
				t.Fatalf("decoded fields differ: %+v", notice)
			}
			buf, err := codec.MarshalSSZ(&v.Fields)
			if err != nil {
				t.Fatal(err)
			}
			if hex.EncodeToString(buf) != v.SSZ {
				t.Errorf("canonical encoding: got %x", buf)
			}
			root, err := codec.HashTreeRoot(&v.Fields)
			if err != nil {
				t.Fatal(err)
			}
			if hex.EncodeToString(root[:]) != v.Root {
				t.Errorf("object root: got %x, want %s", root, v.Root)
			}
		})
	}
	for name, input := range vectors.Invalid {
		t.Run(name, func(t *testing.T) {
			raw, err := hex.DecodeString(input)
			if err != nil {
				t.Fatal(err)
			}
			want := sszutils.ErrUnexpectedEOF
			if name == "trailing_zero" {
				want = sszutils.ErrOffset
			}
			if err := codec.UnmarshalSSZ(new(protocol.RecoveryNotice), raw); !errors.Is(err, want) {
				t.Fatalf("got %v, want %v", err, want)
			}
		})
	}
}

func TestRecoveryNoticeDigests(t *testing.T) {
	var vectors struct {
		IDDomain      string `json:"id_domain"`
		SigningDomain string `json:"signing_domain"`
		Cases         []struct {
			Name       string
			SignedSSZ  string `json:"signed_ssz"`
			NoticeID   string `json:"notice_id"`
			SignDigest string `json:"sign_digest"`
		}
	}
	data, err := os.ReadFile("../spec/testvectors/recovery_digest.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	codec := dynssz.NewDynSsz(nil)
	for _, v := range vectors.Cases {
		t.Run(v.Name, func(t *testing.T) {
			raw, err := hex.DecodeString(v.SignedSSZ)
			if err != nil {
				t.Fatal(err)
			}
			var signed protocol.SignedRecoveryNotice
			if err := codec.UnmarshalSSZ(&signed, raw); err != nil {
				t.Fatal(err)
			}
			id, err := signed.Notice.ID()
			if err != nil {
				t.Fatal(err)
			}
			if hex.EncodeToString(id[:]) != v.NoticeID {
				t.Errorf("notice ID: got %x, want %s", id, v.NoticeID)
			}
			digest, err := signed.Notice.SignDigest()
			if err != nil {
				t.Fatal(err)
			}
			if hex.EncodeToString(digest[:]) != v.SignDigest {
				t.Errorf("sign digest: got %x, want %s", digest, v.SignDigest)
			}
		})
	}
}

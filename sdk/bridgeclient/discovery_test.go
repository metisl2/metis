package bridgeclient

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/protocol/bridge"
)

// The immutable objects and expected MessageIDs are captured from the two
// Accepted checkpoints and ordinary Ethereum deliveries of the Generic gate.
func TestDiscoverRange(t *testing.T) {
	var v struct {
		Source                                            bridge.SourceDomain
		Tree, First, Alternate, Next, FirstRoot, NextRoot common.Hash
		MessageIDs                                        []common.Hash
		Objects                                           map[string]hexutil.Bytes
	}
	raw, err := os.ReadFile("../../spec/testvectors/executor/static-discovery.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	dir := "v1/trees/" + v.Tree.Hex() + "/epochs/0"
	type hash = common.Hash
	var zero hash
	tests := []struct {
		name             string
		latest, root     hash
		live, liveRoot   hash
		same, history    []hash
		usable, expected hash
		nonce, width     uint64
		pages            int
		corruptSame      bool
		wantError        string
	}{
		{"live coverage only", zero, zero, v.First, v.FirstRoot, nil, nil, v.First, v.First, 0, 1, 1, false, ""},
		{"live extends permanent coverage", v.First, v.FirstRoot, v.Next, v.NextRoot, nil, nil, v.Next, v.Next, 1, 1, 1, false, ""},
		{"shared preferred root preserves history budget", v.Next, v.NextRoot, v.Next, v.NextRoot, []hash{v.Next}, []hash{v.First}, v.First, v.First, 0, 1, 2, false, ""},
		{"uncovered root preserves history budget", v.First, v.FirstRoot, zero, zero, []hash{v.First}, []hash{v.Next}, v.Next, v.Next, 1, 1, 1, false, ""},
		{"missing partial tile preserves Envelope budget", v.Next, v.NextRoot, v.First, v.FirstRoot, nil, nil, v.First, v.First, 0, 1, 1, false, ""},
		{"preferred single", v.First, v.FirstRoot, zero, zero, nil, nil, v.First, v.First, 0, 1, 1, false, ""},
		{"preferred contiguous pair", v.Next, v.NextRoot, zero, zero, nil, nil, v.Next, v.Next, 0, 2, 1, false, ""},
		{"same root alternate evidence", v.First, v.FirstRoot, zero, zero, []hash{v.First, v.Alternate}, nil, v.Alternate, v.Alternate, 0, 1, 2, false, ""},
		{"older covering root", v.Next, v.NextRoot, zero, zero, nil, []hash{v.Next, v.First}, v.First, v.First, 0, 1, 2, false, ""},
		{"misplaced same-root entry retried in epoch history", v.Next, v.NextRoot, zero, zero, []hash{v.First}, []hash{v.First}, v.First, v.First, 0, 1, 2, false, ""},
		{"different root in evidence catalog", v.Next, v.NextRoot, zero, zero, []hash{v.First}, nil, v.First, zero, 0, 1, 1, false, "route unavailable"},
		{"catalog page modified", v.First, v.FirstRoot, zero, zero, []hash{v.Alternate}, nil, v.Alternate, zero, 0, 1, 1, true, "route unavailable"},
		{"shared catalog page budget", v.First, v.FirstRoot, zero, zero, []hash{v.First}, []hash{v.Alternate}, v.Alternate, zero, 0, 1, 1, false, "route unavailable"},
		{"historical count excludes second message", v.Next, v.NextRoot, zero, zero, nil, []hash{v.First}, v.First, zero, 1, 1, 1, false, "range or source differs"},
		{"missing preferred reference", zero, zero, zero, zero, nil, []hash{v.Next}, v.Next, v.Next, 1, 1, 1, false, ""},
	}
	t.Run("misfiled tree consumes no envelope budget", func(t *testing.T) {
		otherTree := crypto.Keccak256Hash([]byte("another configured tree"))
		objects := maps.Clone(v.Objects)
		latest, err := json.Marshal(map[string]hash{"rootRef": v.First, "rootIdentity": v.FirstRoot})
		if err != nil {
			t.Fatal(err)
		}
		objects["v1/trees/"+otherTree.Hex()+"/epochs/0/latest.json"] = latest
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "/messages/") {
				t.Error("requested an Envelope from a different tree")
			}
			b, ok := objects[strings.TrimPrefix(r.URL.Path, "/")]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(b)
		}))
		defer s.Close()
		origin, err := url.Parse(s.URL)
		if err != nil {
			t.Fatal(err)
		}
		_, err = discoverRange(t.Context(), s.Client(), origin, v.Source, otherTree, 0, 0, 1, &Limits{EnvelopeBytes: 1 << 20, CatalogPages: 1}, func(context.Context, hash, Proof) (rootAuthentication, error) {
			t.Fatal("misfiled root reached certification")
			return rootAuthentication{}, nil
		})
		if err == nil || !strings.Contains(err.Error(), "unexpected discovery tree") {
			t.Fatal(err)
		}
	})
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			objects := maps.Clone(v.Objects)
			asJSON := func(value map[string]hash) []byte {
				b, e := json.Marshal(value)
				if e != nil {
					t.Fatal(e)
				}
				return b
			}
			if tc.latest != zero {
				objects[dir+"/latest.json"] = asJSON(map[string]hash{"rootRef": tc.latest, "rootIdentity": tc.root})
			}
			if tc.live != zero {
				objects[dir+"/live.json"] = asJSON(map[string]hash{"rootRef": tc.live, "rootIdentity": tc.liveRoot})
			}
			catalog := func(path string, refs []hash, corrupt bool) {
				var head hash
				for _, ref := range slices.Backward(refs) {
					entry := map[string]hash{"rootRef": ref}
					if head != zero {
						entry["previous"] = head
					}
					b := asJSON(entry)
					head = crypto.Keccak256Hash(b)
					objects[path+"/pages/"+head.Hex()+".json"] = b
				}
				if head == zero {
					return
				}
				if corrupt {
					key := path + "/pages/" + head.Hex() + ".json"
					objects[key] = append(objects[key], ' ')
				}
				objects[path+"/index.json"] = asJSON(map[string]hash{"page": head})
			}
			catalog("v1/root-evidence/"+tc.root.Hex(), tc.same, tc.corruptSame)
			catalog(dir+"/roots", tc.history, false)
			budget := int64(1 << 20)
			if tc.name == "missing partial tile preserves Envelope budget" {
				budget = int64(len(objects[dir+"/messages/0"]))
				for key := range objects {
					if strings.HasSuffix(key, ".p/2") {
						delete(objects, key)
					}
				}
			}
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, ok := objects[strings.TrimPrefix(r.URL.Path, "/bucket/")]
				if !ok {
					http.NotFound(w, r)
					return
				}
				_, _ = w.Write(b)
			}))
			defer s.Close()
			origin, err := url.Parse(s.URL + "/bucket/")
			if err != nil {
				t.Fatal(err)
			}
			attempts := map[hash]int{}
			found, err := discoverRange(t.Context(), s.Client(), origin, v.Source, v.Tree, 0, tc.nonce, tc.width, &Limits{EnvelopeBytes: budget, CatalogPages: tc.pages}, func(_ context.Context, ref hash, _ Proof) (rootAuthentication, error) {
				attempts[ref]++
				if ref != tc.usable {
					return rootAuthentication{}, errors.New("route unavailable")
				}
				return rootAuthentication{ref: ref}, nil
			})
			ref, proof := found.auth.ref, found.Proof
			if tc.name == "same root alternate evidence" {
				one := int64(len(objects[dir+"/messages/0"]))
				alt, budgetErr := discoverRange(t.Context(), s.Client(), origin, v.Source, v.Tree, 0, 0, 1, &Limits{EnvelopeBytes: one, CatalogPages: tc.pages}, func(_ context.Context, ref hash, _ Proof) (rootAuthentication, error) {
					if ref == v.Alternate {
						return rootAuthentication{ref: ref}, nil
					}
					return rootAuthentication{}, errors.New("route unavailable")
				})
				if budgetErr != nil || alt.auth.ref != v.Alternate {
					t.Fatal("alternative evidence downloaded the same Envelope twice", alt, budgetErr)
				}
				// A partial response consumes its bytes, even if no proof can be built.
				_, budgetErr = discoverRange(t.Context(), s.Client(), origin, v.Source, v.Tree, 0, 0, 1, &Limits{EnvelopeBytes: one - 1, CatalogPages: tc.pages}, func(context.Context, hash, Proof) (rootAuthentication, error) {
					return rootAuthentication{}, errors.New("route unavailable")
				})
				if budgetErr == nil || !strings.Contains(budgetErr.Error(), "envelope budget exhausted") {
					t.Fatal("alternative evidence reset the download budget", budgetErr)
				}
			}
			for ref, n := range attempts {
				if n != 1 {
					t.Fatalf("checked route %s %d times", ref, n)
				}
			}
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) || ref != zero {
					t.Fatalf("ref %s, error %v", ref, err)
				}
				return
			}
			if err != nil || ref != tc.expected || !slices.Equal(proof.MessageIDs, v.MessageIDs[tc.nonce:tc.nonce+tc.width]) {
				t.Fatalf("ref %s messages %v error %v", ref, proof.MessageIDs, err)
			}
		})
	}
}

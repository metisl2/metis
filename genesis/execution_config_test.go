package genesis

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/params/forks"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/protocol"
)

func TestExecutionConfigurationCommitment(t *testing.T) {
	const path = "../spec/testvectors/execution-config.json"
	vector, err := jsonfile.Read[struct {
		ChainConfig                                     params.ChainConfig
		ExecutionConfigRoot, GenesisBlockID             common.Hash
		FutureBogotaTime                                uint64
		FutureExecutionConfigRoot, FutureGenesisBlockID common.Hash
	}](path)
	if err != nil {
		t.Fatal(err)
	}
	img := image(t, manifestPath)
	config := initialExecutionConfig
	if !reflect.DeepEqual(img.Execution.Config, &vector.ChainConfig) {
		t.Fatalf("execution configuration differs from locked baseline: %v", img.Execution.Config)
	}
	if got := img.Execution.Config.BlobConfig(forks.Amsterdam); !reflect.DeepEqual(got, params.DefaultPragueBlobConfig) {
		t.Fatalf("Amsterdam blob parameters differ from Prague: %v", got)
	}
	check := func(wantRoot, wantBlock common.Hash) {
		t.Helper()
		root, err := protocol.HashTreeRoot(&config)
		if err != nil || root != wantRoot {
			t.Fatalf("configuration root %s: %v", root, err)
		}
		block, err := headerID(img.manifest, img.Commitments, root)
		if err != nil || block != wantBlock {
			t.Fatalf("genesis block ID %s: %v", block, err)
		}
	}
	refresh := os.Getenv("METIS_REFRESH_EXECUTION_CONFIG_VECTOR") == "1"
	if refresh {
		vector.GenesisBlockID = img.Commitments.GenesisBlockID
	}
	check(vector.ExecutionConfigRoot, vector.GenesisBlockID)
	if img.Commitments.GenesisBlockID != vector.GenesisBlockID {
		t.Fatal("genesis builder used another configuration root")
	}
	config.ForkTimes.Bogota = forkActivation{Enabled: true, Activation: vector.FutureBogotaTime}
	img.Execution.Config = config.chainConfig(img.manifest.ChainID)
	futureFork := img.Execution.Config.LatestFork(vector.FutureBogotaTime)
	if got := img.Execution.Config.BlobConfig(futureFork); futureFork != forks.Bogota || !reflect.DeepEqual(got, params.DefaultPragueBlobConfig) {
		t.Fatalf("post-Amsterdam fork did not inherit Prague blob parameters: %v, %v", futureFork, got)
	}
	if got := img.Execution.ToBlock().Hash(); got != img.Commitments.ExecutionBlockHash {
		t.Fatalf("future fork changed execution Genesis hash: %s", got)
	}
	if refresh {
		vector.FutureGenesisBlockID, err = headerID(img.manifest, img.Commitments, vector.FutureExecutionConfigRoot)
		if err != nil {
			t.Fatal(err)
		}
	}
	check(vector.FutureExecutionConfigRoot, vector.FutureGenesisBlockID)
	if refresh {
		raw, err := json.MarshalIndent(vector, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(raw, '\n'), 0644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestUnsupportedInitialVersion(t *testing.T) {
	for name, id := range map[string]protocol.ProtocolVersion{"missing": 0, "zero": 0, "unknown": 2} {
		t.Run(name, func(t *testing.T) {
			manifest := writeManifest(t, func(m *Manifest) { m.ProtocolVersion = id })
			if name == "missing" {
				fields, err := jsonfile.Read[map[string]json.RawMessage](manifest)
				if err != nil {
					t.Fatal(err)
				}
				delete(fields, "ProtocolVersion")
				raw, err := json.Marshal(fields)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(manifest, raw, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := Build(manifest, authorityPath, evidencePath, "../contracts/out"); err == nil || err.Error() != fmt.Sprintf("unsupported initial protocol version %d", id) {
				t.Fatalf("unexpected validation: %v", err)
			}
		})
	}
}

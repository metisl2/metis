package publication

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/executor/imt"
	"github.com/metisl2/metis/protocol/bridge"
)

func abiField(name string) abi.Argument {
	t, err := abi.NewType(name, "", nil)
	if err != nil {
		panic(err)
	}
	return abi.Argument{Type: t}
}

var (
	bytes32ABI    = abiField("bytes32")
	bytesABI      = abiField("bytes")
	bytesArrayABI = abiField("bytes[]")
	evidenceABI   = abi.Arguments{abiField("uint64"), bytes32ABI, bytes32ABI, bytes32ABI, bytesArrayABI, bytesArrayABI, bytesArrayABI}
	finalityABI   = abi.Arguments{bytes32ABI, bytesABI, bytesABI}
)

// Authentication carries the evidence used by the contract for a specific root.
type Authentication struct {
	Height               uint64
	Accepted, Checkpoint common.Hash
	PublicValues, Proof  []byte
	Opening              OutboxOpening
}

type OutboxOpening struct {
	Account, Count, Root [][]byte
}

func (a Authentication) objects(r bridge.RootIdentity, record []byte) (Manifest, map[string][]byte, error) {
	root, err := r.EncodeABI()
	if err != nil {
		return Manifest{}, nil, err
	}
	rootID, err := r.ID()
	if err != nil {
		return Manifest{}, nil, err
	}
	finality, err := finalityABI.Pack(a.Checkpoint, a.PublicValues, a.Proof)
	if err != nil {
		return Manifest{}, nil, err
	}
	evidence, err := evidenceABI.Pack(a.Height, a.Accepted, crypto.Keccak256Hash(finality), crypto.Keccak256Hash(record),
		a.Opening.Account, a.Opening.Count, a.Opening.Root)
	if err != nil {
		return Manifest{}, nil, err
	}
	id := tagged("ROOT_EVIDENCE", evidence)
	m := Manifest{Tree: imt.TreeID(r), Epoch: r.Epoch, Count: r.EpochCount, Profile: imt.TileProfileID,
		RootIdentity: rootID, Evidence: id}
	ref := m.refBytes()
	m.RootRef = tagged("ROOT_REF", ref)
	return m, map[string][]byte{
		fmt.Sprintf(rootObjectPath, rootID):             root,
		fmt.Sprintf(rootRefObjectPath, m.RootRef):       ref,
		fmt.Sprintf(evidenceObjectPath, rootID, id):     evidence,
		fmt.Sprintf(finalityObjectPath, a.Accepted, id): finality,
		fmt.Sprintf(acceptedObjectPath, a.Accepted):     record,
	}, nil
}

// Stage durably prepares the exact object bundle before making its task visible.
func (a Authentication) Stage(r bridge.RootIdentity, record []byte, stage, inbox string, finalEpoch bool) error {
	stage, err := filepath.Abs(stage)
	if err != nil {
		return err
	}
	m, objects, err := a.objects(r, record)
	if err != nil {
		return err
	}
	for key, raw := range objects {
		if err := stageFile(filepath.Join(stage, key), raw); err != nil {
			return err
		}
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if err := stageFile(filepath.Join(stage, "manifests", m.RootRef.Hex()+".json"), append(raw, '\n')); err != nil {
		return err
	}
	raw, err = json.Marshal(Task{Manifest: m, Height: a.Height, Stage: stage, FinalEpoch: finalEpoch})
	if err != nil {
		return err
	}
	return stageFile(filepath.Join(inbox, m.RootRef.Hex()+".json"), append(raw, '\n'))
}

func stageFile(path string, raw []byte) error {
	dir := filepath.Dir(path)
	if err := EnsureStagingDir(dir); err != nil {
		return err
	}
	temp, err := os.CreateTemp(dir, ".stage-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(temp.Name()) }()
	if _, err = temp.Write(raw); err == nil {
		err = temp.Sync()
	}
	if err = errors.Join(err, temp.Close()); err != nil {
		return err
	}
	if err := os.Link(temp.Name(), path); errors.Is(err, fs.ErrExist) {
		existing, err := os.ReadFile(path) // #nosec G304 -- configured local staging.
		if err != nil {
			return err
		}
		if !bytes.Equal(existing, raw) {
			return fmt.Errorf("immutable staging conflict at %s", path)
		}
	} else if err != nil {
		return err
	}
	return syncStageDir(dir)
}

// EnsureStagingDir creates a directory and durably links any new parents.
func EnsureStagingDir(dir string) error {
	return ensureStagingDir(dir, syncStageDir)
}

func ensureStagingDir(dir string, syncDir func(string) error) error {
	info, err := os.Stat(dir)
	if err == nil && info.IsDir() {
		// A previous attempt may have created this directory before syncing its entry.
		err := syncDir(filepath.Dir(dir))
		if errors.Is(err, fs.ErrPermission) {
			// An operator can provide an Inbox below a traversal-only parent.
			return nil
		}
		return err
	}
	if !errors.Is(err, fs.ErrNotExist) {
		if err == nil {
			err = fmt.Errorf("staging parent is not a directory: %s", dir)
		}
		return err
	}
	parent := filepath.Dir(dir)
	if err := ensureStagingDir(parent, syncDir); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return syncDir(parent)
}

func syncStageDir(dir string) error {
	f, err := os.Open(dir) // #nosec G304 -- configured local staging directory.
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

// Authentication decodes the canonical frozen evidence and finality ABI.
func (f FrozenEvidence) Authentication() (Authentication, error) {
	e, err := unpackExact(evidenceABI, f.Evidence)
	if err != nil {
		return Authentication{}, fmt.Errorf("frozen RootEvidence: %w", err)
	}
	finality, err := unpackExact(finalityABI, f.Finality)
	if err != nil {
		return Authentication{}, fmt.Errorf("frozen finality: %w", err)
	}
	if common.Hash(e[1].([32]byte)) != f.Accepted || e[0].(uint64) != f.Snapshot.Head.H {
		return Authentication{}, errors.New("frozen evidence differs from Accepted snapshot")
	}
	return Authentication{
		Height: e[0].(uint64), Accepted: f.Accepted, Checkpoint: finality[0].([32]byte),
		PublicValues: finality[1].([]byte), Proof: finality[2].([]byte),
		Opening: OutboxOpening{e[4].([][]byte), e[5].([][]byte), e[6].([][]byte)},
	}, nil
}

func unpackExact(args abi.Arguments, raw []byte) ([]any, error) {
	values, err := args.Unpack(raw)
	if err != nil {
		return nil, err
	}
	encoded, err := args.Pack(values...)
	if err == nil && !bytes.Equal(encoded, raw) {
		err = errors.New("noncanonical frozen ABI")
	}
	return values, err
}

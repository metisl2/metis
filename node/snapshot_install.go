package node

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/ethereum/go-ethereum/ethdb/pebble"
	"github.com/gofrs/flock"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/protocol"
	chainsnapshot "github.com/metisl2/metis/snapshot"
	"github.com/metisl2/metis/storage"
)

const (
	snapshotInstallDir = ".snapshot-install"
	snapshotJobFile    = "job.json"
)

type snapshotJob struct {
	Snapshot *chainsnapshot.Snapshot
	Trust    chainsnapshot.Trust
}

func syncDirectory(path string) error {
	d, err := os.Open(path) // #nosec G304 G703 -- operator-selected installation directory.
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// InstallSnapshot records the operator-selected job before touching either store.
func InstallSnapshot(dir string, image *genesis.Image, s *chainsnapshot.Snapshot, trust chainsnapshot.Trust) error {
	if s == nil {
		return errors.New("missing snapshot")
	}
	return runSnapshotJob(dir, image, &snapshotJob{s, trust}, nil)
}

// ResumeSnapshot completes the durable job before normal node initialization.
func ResumeSnapshot(dir string, image *genesis.Image) error {
	return runSnapshotJob(dir, image, nil, nil)
}

// CheckPendingSnapshot checks the journal and its authenticated endpoint
// without resuming installation or cleaning up interrupted writes.
func CheckPendingSnapshot(dir string, image *genesis.Image) error {
	job, err := readSnapshotJob(filepath.Join(dir, snapshotInstallDir))
	if err != nil {
		return err
	}
	if err := checkSnapshotDirectory(dir, false); err != nil {
		return err
	}
	_, err = job.Snapshot.Accepted(image, job.Trust)
	return err
}

func runSnapshotJob(dir string, image *genesis.Image, requested *snapshotJob, afterSync func(string)) error {
	pending := filepath.Join(dir, snapshotInstallDir)
	if requested == nil {
		if _, err := os.Stat(pending); err != nil { // #nosec G703 -- fixed staging directory beneath the selected data directory.
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
	}
	// The node directory remains in place across preparation, publication and
	// cleanup, including a crash before the journal itself exists.
	lock := flock.New(dir, flock.SetFlag(os.O_RDONLY))
	ok, err := lock.TryLock()
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("snapshot installation active")
	}
	defer func() { _ = lock.Close() }()
	job, err := loadSnapshotJob(dir, pending, requested)
	if err != nil || job == nil {
		return err
	}
	final := filepath.Join(dir, "genesis")
	if _, err = os.Stat(final); err == nil { // #nosec G703 -- fixed database directory beneath the selected data directory.
		if err = job.checkPublished(final, image); err != nil {
			return err
		}
	} else if errors.Is(err, os.ErrNotExist) {
		if err = job.publish(dir, pending, image, afterSync); err != nil {
			return err
		}
	} else {
		return err
	}
	return discardSnapshotJob(dir, pending)
}

func readSnapshotJob(pending string) (*snapshotJob, error) {
	saved, err := jsonfile.Read[snapshotJob](filepath.Join(pending, snapshotJobFile))
	if err != nil {
		return nil, err
	}
	if saved.Snapshot == nil {
		return nil, errors.New("missing pending snapshot")
	}
	return &saved, nil
}

func loadSnapshotJob(dir, pending string, requested *snapshotJob) (*snapshotJob, error) {
	saved, err := readSnapshotJob(pending)
	if err == nil {
		if requested != nil && saved.Trust != requested.Trust {
			return nil, errors.New("different pending snapshot installation")
		}
		return saved, checkSnapshotDirectory(dir, true)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if requested == nil {
		// Interrupted before journal publication or after job completion.
		return nil, os.RemoveAll(pending) // #nosec G703 -- private installation staging area.
	}
	if err := checkSnapshotDirectory(dir, false); err != nil {
		return nil, err
	}
	return requested, requested.write(dir, pending)
}

func (job *snapshotJob) write(dir, pending string) error {
	if err := os.MkdirAll(pending, 0700); err != nil { // #nosec G703 -- fixed staging directory beneath the selected data directory.
		return err
	}
	tmp := filepath.Join(pending, "job.tmp")
	file, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600) // #nosec G304 G703 -- fixed name in locked staging directory.
	if err != nil {
		return err
	}
	if err = errors.Join(json.NewEncoder(file).Encode(job), file.Sync(), file.Close()); err != nil {
		return err
	}
	if err = os.Rename(tmp, filepath.Join(pending, snapshotJobFile)); err != nil { // #nosec G703 -- same private directory.
		return err
	}
	return errors.Join(syncDirectory(pending), syncDirectory(dir))
}

// Unlink the journal first so startup can clean up after an interruption.
func discardSnapshotJob(dir, pending string) error {
	if err := os.Remove(filepath.Join(pending, snapshotJobFile)); err != nil { // #nosec G703 -- fixed journal name within the locked staging directory.
		return err
	}
	if err := os.RemoveAll(pending); err != nil { // #nosec G703 -- private installation staging area.
		return err
	}
	return syncDirectory(dir)
}

func checkSnapshotDirectory(dir string, allowInstalled bool) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		switch entry.Name() {
		case "network.json", "peer.key", storage.ObserverLockFile, snapshotInstallDir:
			continue
		case "genesis":
			if allowInstalled {
				continue
			}
		}
		return fmt.Errorf("snapshot requires a fresh node directory: found %s", entry.Name())
	}
	return nil
}

func (job *snapshotJob) publish(dir, pending string, image *genesis.Image, afterSync func(string)) error {
	final := filepath.Join(dir, "genesis")
	stage := filepath.Join(pending, "work")
	if err := os.RemoveAll(stage); err != nil { // #nosec G703 -- work is the locked job's disposable staging directory.
		return err
	}
	if err := image.Install(stage); err != nil {
		return err
	}
	n, err := OpenNode(stage, image)
	if err != nil {
		return err
	}
	n.afterSync = afterSync
	if err = errors.Join(n.installSnapshot(job.Snapshot, job.Trust), n.Close()); err != nil {
		return errors.Join(err, discardSnapshotJob(dir, pending))
	}
	if err = syncDirectory(filepath.Join(stage, "genesis")); err != nil {
		return err
	}
	if err = os.Rename(filepath.Join(stage, "genesis"), final); err != nil { // #nosec G703 -- fixed source and target in the same operator-selected data directory.
		return err
	}
	if err = syncDirectory(dir); err != nil {
		return err
	}
	if afterSync != nil {
		afterSync("installed")
	}
	return nil
}

// Check ownership read-only before normal recovery could replay a foreign WAL.
func (job *snapshotJob) checkPublished(final string, image *genesis.Image) error {
	cl, err := pebble.New(filepath.Join(final, "cl"), 16, 16, "", true)
	if err != nil {
		return err
	}
	defer func() { _ = cl.Close() }()
	raw, err := cl.Get([]byte(snapshotBaseKey))
	if err != nil {
		return err
	}
	var saved durableSnapshot
	if err = json.Unmarshal(raw, &saved); err != nil {
		return err
	}
	if saved.Trust != job.Trust {
		return errors.New("installed snapshot belongs to a different job")
	}
	h, err := saved.head(image)
	if err != nil {
		return err
	}
	raw, err = cl.Get([]byte(storage.CommonHeadKey))
	if err != nil {
		return err
	}
	var installed protocol.Head
	if err = protocol.UnmarshalSSZ(&installed, raw); err != nil {
		return err
	}
	pending, err := cl.Has([]byte(storage.PendingRecordKey))
	if err != nil {
		return err
	}
	if pending || installed != h {
		return errors.New("existing chain conflicts with pending snapshot")
	}
	return nil
}

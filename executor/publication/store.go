// Package publication publishes certified Executor objects to an S3 origin.
package publication

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/protocol"
)

type Store struct {
	Client *s3.Client
	Bucket string
}

func code(err error, names ...string) bool {
	if api, ok := errors.AsType[smithy.APIError](err); ok {
		for _, n := range names {
			if api.ErrorCode() == n {
				return true
			}
		}
	}
	return false
}

func (s Store) read(ctx context.Context, key string, limit int64) ([]byte, string, error) {
	r, err := s.Client.GetObject(ctx, &s3.GetObjectInput{Bucket: &s.Bucket, Key: &key})
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = r.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return nil, "", err
	}
	if int64(len(raw)) > limit {
		return nil, "", fmt.Errorf("oversize object %s", key)
	}
	if r.ETag == nil || *r.ETag == "" {
		return nil, "", errors.New("missing storage version")
	}
	return raw, *r.ETag, nil
}

func (s Store) put(ctx context.Context, key string, data []byte, match string, immutable bool) error {
	cache := "no-cache"
	if immutable {
		cache = "public, max-age=31536000, immutable"
	}
	contentType := "application/octet-stream"
	if path.Ext(key) == ".json" {
		contentType = "application/json"
	}
	in := &s3.PutObjectInput{Bucket: &s.Bucket, Key: &key, Body: bytes.NewReader(data), ContentType: &contentType, CacheControl: &cache}
	if match == "" {
		in.IfNoneMatch = aws.String("*")
	} else {
		in.IfMatch = &match
	}
	_, err := s.Client.PutObject(ctx, in)
	return err
}

// Immutable reconciles uncertain writes against exact readable bytes. A failed
// compare never overwrites the object, even when its length and ETag look right.
func (s Store) Immutable(ctx context.Context, key string, data []byte) error {
	writeErr := s.put(ctx, key, data, "", true)
	actual, _, err := s.read(ctx, key, int64(len(data)))
	if err != nil {
		return fmt.Errorf("verify %s: %w", key, errors.Join(writeErr, err))
	}
	if !bytes.Equal(data, actual) {
		return fmt.Errorf("conflicting immutable object %s", key)
	}
	return nil
}

const (
	rootObjectPath     = "v1/roots/%s/root.bin"
	rootRefObjectPath  = "v1/rootrefs/%s.bin"
	evidenceObjectPath = "v1/root-evidence/%s/%s.bin"
	acceptedObjectPath = "v1/accepted/%s/record.bin"
)

type Manifest struct {
	Tree              common.Hash                `json:"tree"`
	Epoch             uint64                     `json:"epoch,string"`
	Count             uint64                     `json:"count,string"`
	TileFormatVersion protocol.TileFormatVersion `json:"tileFormatVersion"`
	RootIdentity      common.Hash                `json:"rootIdentity"`
	Evidence          common.Hash                `json:"evidence"`
	RootRef           common.Hash                `json:"rootRef"`
}

func (m Manifest) refBytes() []byte {
	raw := make([]byte, 3*common.HashLength)
	copy(raw, m.RootIdentity[:])
	binary.BigEndian.PutUint32(raw[60:64], uint32(m.TileFormatVersion))
	copy(raw[64:], m.Evidence[:])
	return raw
}

type catalogHead struct {
	Page common.Hash `json:"page"`
}
type catalogPage struct {
	RootRef  common.Hash  `json:"rootRef"`
	Previous *common.Hash `json:"previous,omitempty"`
}

const metadataLimit = 4096

// update retries on a concurrent publisher. Other errors leave the task
// replayable, including a response lost after a successful CAS.
func (s Store) update(ctx context.Context, key string, change func([]byte) ([]byte, error)) error {
	for {
		raw, version, err := s.read(ctx, key, metadataLimit)
		if err != nil && !code(err, "NoSuchKey", "NotFound") {
			return err
		}
		next, err := change(raw)
		if err != nil || next == nil {
			return err
		}
		err = s.put(ctx, key, next, version, false)
		if code(err, "PreconditionFailed", "ConditionalRequestConflict") {
			continue
		}
		return err
	}
}

// Record the head preceding the first append attempt. On an uncertain CAS we
// only inspect pages newer than that head to recover exact membership.
func (s Store) catalog(ctx context.Context, ledger *pebble.DB, dir string, ref common.Hash) error {
	memberKey := dir + "/members/" + ref.Hex()
	marker, _, err := s.read(ctx, memberKey, common.HashLength)
	if err == nil {
		if !bytes.Equal(marker, ref[:]) {
			return errors.New("conflicting catalog membership")
		}
		return nil
	}
	if !code(err, "NoSuchKey", "NotFound") {
		return err
	}
	err = s.update(ctx, dir+"/index.json", func(raw []byte) ([]byte, error) {
		return s.appendPage(ctx, ledger, dir, ref, raw)
	})
	if err != nil {
		return err
	}
	return s.Immutable(ctx, memberKey, ref[:])
}

func catalogDirs(m Manifest) [2]string {
	return [2]string{"v1/root-evidence/" + m.RootIdentity.Hex(), fmt.Sprintf("v1/trees/%s/epochs/%d/roots", m.Tree, m.Epoch)}
}

// Discover exposes verified dependencies. Only append operations
// update history. An older task can fill history without replacing latest.
func (s Store) Discover(ctx context.Context, ledger *pebble.DB, m Manifest) error {
	epoch := fmt.Sprintf("v1/trees/%s/epochs/%d", m.Tree.Hex(), m.Epoch)
	if err := s.Immutable(ctx, fmt.Sprintf("%s/counts/%d", epoch, m.Count), m.RootIdentity[:]); err != nil {
		return err
	}
	for _, dir := range catalogDirs(m) {
		if err := s.catalog(ctx, ledger, dir, m.RootRef); err != nil {
			return err
		}
	}
	return s.prefer(ctx, epoch, m)
}

func (s Store) prefer(ctx context.Context, epoch string, m Manifest) error {
	return s.update(ctx, epoch+"/latest.json", func(raw []byte) ([]byte, error) {
		if raw != nil {
			var current Manifest
			if err := json.Unmarshal(raw, &current); err != nil {
				return nil, err
			}
			if current.Tree != m.Tree || current.Epoch != m.Epoch {
				return nil, errors.New("discovery domain mismatch")
			}
			if current.Count == m.Count && current.RootIdentity != m.RootIdentity {
				return nil, errors.New("conflicting root at historical count")
			}
			if current.Count >= m.Count {
				return nil, nil
			}
		}
		return json.Marshal(m)
	})
}

func (s Store) appendPage(ctx context.Context, ledger *pebble.DB, dir string, ref common.Hash, raw []byte) ([]byte, error) {
	var head catalogHead
	var page catalogPage
	page.RootRef = ref
	if raw != nil {
		if err := json.Unmarshal(raw, &head); err != nil {
			return nil, err
		}
		page.Previous = &head.Page
	}
	begin := dir + "/appends/" + ref.Hex()
	err := s.put(ctx, begin, head.Page[:], "", true)
	if err != nil {
		if !code(err, "PreconditionFailed", "ConditionalRequestConflict") {
			return nil, err
		}
		applied, err := s.appendApplied(ctx, dir, begin, page.Previous, ref)
		if err != nil || applied {
			return nil, err
		}
	}
	return s.writePage(ctx, ledger, dir, page)
}

// Save the exact link before exposing its digest. Concurrent catalog writers
// can change the predecessor, so replaying a task alone cannot restore the page.
func (s Store) writePage(ctx context.Context, ledger *pebble.DB, dir string, page catalogPage) ([]byte, error) {
	data, err := json.Marshal(page)
	if err != nil {
		return nil, err
	}
	id := crypto.Keccak256Hash(data)
	if err = ledger.Set(pageKey(id), data, pebble.Sync); err != nil {
		return nil, err
	}
	if err = s.Immutable(ctx, dir+"/pages/"+id.Hex()+".json", data); err != nil {
		return nil, err
	}
	return json.Marshal(catalogHead{id})
}

func pageKey(id common.Hash) []byte {
	return append([]byte("catalog-page/"), id[:]...)
}

func (s Store) appendApplied(ctx context.Context, dir, begin string, at *common.Hash, ref common.Hash) (bool, error) {
	base, _, err := s.read(ctx, begin, common.HashLength)
	if err != nil {
		return false, err
	}
	if len(base) != common.HashLength {
		return false, errors.New("invalid catalog append anchor")
	}

	for at != nil && *at != common.Hash(base) {
		data, _, err := s.read(ctx, dir+"/pages/"+at.Hex()+".json", metadataLimit)
		if err != nil {
			return false, err
		}
		if crypto.Keccak256Hash(data) != *at {
			return false, errors.New("catalog page digest mismatch")
		}
		var p catalogPage
		if err = json.Unmarshal(data, &p); err != nil {
			return false, err
		}
		if p.RootRef == ref {
			return true, nil
		}
		at = p.Previous
	}
	if at == nil && common.Hash(base) != (common.Hash{}) {
		return false, errors.New("catalog lost append anchor")
	}
	return false, nil
}

func livePath(m Manifest) string {
	return fmt.Sprintf("v1/trees/%s/epochs/%d/live.json", m.Tree, m.Epoch)
}

// SetLive retries version races only after rechecking both pointer identity
// and canonicality. A delayed withdrawal must not erase a replacement.
func (s Store) SetLive(ctx context.Context, expected Manifest, next *Manifest, canonical func() error) error {
	return s.setLive(ctx, expected, next, next == nil, canonical)
}

// ReplaceLive rolls back the displaced reference only, even across CAS retries.
func (s Store) ReplaceLive(ctx context.Context, expected Manifest, next *Manifest, canonical func() error) error {
	return s.setLive(ctx, expected, next, true, canonical)
}

func (s Store) setLive(ctx context.Context, expected Manifest, next *Manifest, conditional bool, canonical func() error) error {
	return s.update(ctx, livePath(expected), func(raw []byte) ([]byte, error) {
		var prior *Manifest
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &prior); err != nil {
				return nil, err
			}
		}
		if conditional && (prior == nil || prior.RootRef != expected.RootRef) {
			return nil, nil
		}
		if prior != nil && next != nil {
			if prior.Tree != next.Tree || prior.Epoch != next.Epoch || prior.Count == next.Count && prior.RootIdentity != next.RootIdentity {
				return nil, errors.New("conflicting live root")
			}
			if *prior == *next {
				return nil, nil
			}
		}
		if err := canonical(); err != nil {
			return nil, err
		}
		return json.Marshal(next)
	})
}

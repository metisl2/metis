// Package dastore stores the immutable original bytes of Metis DA batches.
package dastore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"golang.org/x/sync/errgroup"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/jsonfile"
)

type Target struct {
	Bucket, Region, Endpoint, Prefix string
}

type Store struct {
	client *s3.Client
	target Target
}

func Open(ctx context.Context, file string) (*Store, error) {
	target, err := jsonfile.Strict[Target](file)
	if err != nil {
		return nil, err
	}
	target, err = target.normalize()
	if err != nil {
		return nil, err
	}
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(target.Region))
	if err != nil {
		return nil, err
	}
	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		if target.Endpoint != "" {
			o.BaseEndpoint, o.UsePathStyle = aws.String(target.Endpoint), true
		}
	})
	return &Store{client: client, target: target}, nil
}

func (target Target) normalize() (Target, error) {
	if target.Bucket == "" || target.Region == "" {
		return target, errors.New("S3 DA archive requires a bucket and region")
	}
	if target.Endpoint != "" {
		u, err := url.Parse(target.Endpoint)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return target, errors.New("invalid S3 DA archive endpoint")
		}
	}
	target.Prefix = strings.Trim(target.Prefix, "/")
	for component := range strings.SplitSeq(target.Prefix, "/") {
		if component == ".." {
			return target, errors.New("invalid S3 DA archive prefix")
		}
	}
	return target, nil
}

func ManifestKey(network, batch common.Hash) string {
	return path.Join(network.Hex(), batch.Hex(), "manifest.abi")
}

func BlobKey(network, batch common.Hash, index int) string {
	return path.Join(network.Hex(), batch.Hex(), "blobs", fmt.Sprint(index))
}

func (s Store) read(ctx context.Context, key string, length int) ([]byte, error) {
	key = path.Join(s.target.Prefix, key)
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: &s.target.Bucket, Key: &key})
	if err != nil {
		return nil, err
	}
	defer func() { _ = out.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(out.Body, int64(length)+1))
	if err != nil {
		return nil, err
	}
	if len(data) != length {
		return nil, fmt.Errorf("object %s has length %d, expected %d", key, len(data), length)
	}
	return data, nil
}

func (s Store) immutable(ctx context.Context, key string, data []byte) error {
	object := path.Join(s.target.Prefix, key)
	_, writeErr := s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: &s.target.Bucket, Key: &object, Body: bytes.NewReader(data), IfNoneMatch: aws.String("*"),
	})
	got, err := s.read(ctx, key, len(data))
	if err != nil {
		return errors.Join(writeErr, err)
	}
	if !bytes.Equal(got, data) {
		return fmt.Errorf("immutable object %s differs", key)
	}
	return nil
}

// Limit simultaneous S3 requests, Prepared reads and commitment checks.
const archiveWorkers = 8

// Archive verifies existing objects and fills gaps from the authenticated source.
// Publish the manifest only after every Blob is durable.
func (s Store) Archive(ctx context.Context, m da.BatchManifest, id common.Hash, hashes []common.Hash, load func(context.Context, int) ([]byte, error)) error {
	manifest, err := m.ABIEncode()
	if err != nil {
		return err
	}
	verify := func(ctx context.Context, i int) error {
		key := BlobKey(m.NetworkInstanceID, id, i)
		if err := s.archiveBlob(ctx, key, hashes[i], func() ([]byte, error) { return load(ctx, i) }); err != nil {
			return fmt.Errorf("archive %s, Batch %s Blob %d: %w", s.target.Bucket, id, i, err)
		}
		return nil
	}
	// Check the first position before fanning out across a missing bucket.
	if len(hashes) > 0 {
		if err := verify(ctx, 0); err != nil {
			return err
		}
	}
	group, work := errgroup.WithContext(ctx)
	group.SetLimit(archiveWorkers)
	for i := 1; i < len(hashes) && work.Err() == nil; i++ {
		group.Go(func() error { return verify(work, i) })
	}
	if err := group.Wait(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.immutable(ctx, ManifestKey(m.NetworkInstanceID, id), manifest); err != nil {
		return fmt.Errorf("archive %s, Batch %s Manifest: %w", s.target.Bucket, id, err)
	}
	return nil
}

func (s Store) archiveBlob(ctx context.Context, key string, hash common.Hash, load func() ([]byte, error)) error {
	data, readErr := s.read(ctx, key, len(kzg4844.Blob{}))
	if readErr != nil {
		var err error
		data, err = load()
		if err != nil {
			return errors.Join(readErr, err)
		}
	}
	if _, err := DecodeBlob(data, hash); err != nil {
		return fmt.Errorf("immutable object %s: %w", key, err)
	}
	if readErr == nil {
		return nil
	}
	return s.immutable(ctx, key, data)
}

func DecodeBlob(data []byte, hash common.Hash) (kzg4844.Blob, error) {
	var blob kzg4844.Blob
	if len(data) != len(blob) {
		return blob, errors.New("invalid Blob length")
	}
	copy(blob[:], data)
	c, err := kzg4844.BlobToCommitment(&blob)
	if err != nil || kzg4844.CalcBlobHashV1(sha256.New(), &c) != hash {
		return blob, errors.New("blob differs from Manifest")
	}
	return blob, nil
}

func (s Store) ReadBlob(ctx context.Context, m da.BatchManifest, id common.Hash, index int, expected common.Hash) (kzg4844.Blob, error) {
	var blob kzg4844.Blob
	key := BlobKey(m.NetworkInstanceID, id, index)
	data, err := s.read(ctx, key, len(blob))
	if err == nil {
		blob, err = DecodeBlob(data, expected)
	}
	if err != nil {
		return blob, fmt.Errorf("archive %s, Batch %s Blob %d: %w", s.target.Bucket, id, index, err)
	}
	return blob, nil
}

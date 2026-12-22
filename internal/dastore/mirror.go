package dastore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"

	"github.com/metisl2/metis/da"
)

var ErrInvalidMirrorBlob = errors.New("invalid mirror blob")

func FetchBlob(ctx context.Context, expected common.Hash, urls []string, dst io.Writer) error {
	var reasons []error
	for _, url := range urls {
		var blob kzg4844.Blob
		read, cancel := context.WithTimeout(ctx, 30*time.Second)
		data, err := readMirror(read, url, len(blob))
		cancel()
		if err != nil {
			if errors.Is(err, errObjectTooLarge) {
				err = errors.Join(ErrInvalidMirrorBlob, err)
			}
			reasons = append(reasons, err)
			continue
		}
		if _, err := da.MatchBlob(data, expected); err != nil {
			reasons = append(reasons, errors.Join(ErrInvalidMirrorBlob, err))
			continue
		}
		_, err = dst.Write(data)
		return err
	}
	return errors.Join(reasons...)
}

var errObjectTooLarge = errors.New("blob object exceeds extent")

func readMirror(ctx context.Context, url string, maximum int) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("mirror returned HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, int64(maximum)+1))
	if len(data) > maximum {
		return nil, errObjectTooLarge
	}
	return data, err
}

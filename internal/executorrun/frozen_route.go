package executorrun

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/executor/publication"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/abimethod"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol/bridge"
)

func (c proofConfig) routeWork() string {
	if c.EvidenceWork != "" {
		return c.EvidenceWork
	}
	return filepath.Dir(c.Network)
}

func frozenRoute(work string, image *genesis.Image) publication.RouteCheck {
	return func(ctx context.Context, f publication.FrozenEvidence) (*publication.Retirement, error) {
		a, err := f.Authentication()
		if err != nil {
			return nil, err
		}
		d := readyEvidence{AcceptedID: a.Accepted, Checkpoint: a.Checkpoint, Height: a.Height}
		post, err := verifyDemandPostAnchor(work, image, d)
		if err != nil {
			return nil, err
		}
		if err := f.Snapshot.MatchAccepted(post); err != nil {
			return nil, errors.Join(l1source.ErrFinalityConflict, err)
		}
		approved, _ := image.AcceptedRoute()
		if !bytes.Equal(post.RecordABI(approved.SettlementProfile), f.Record) {
			return nil, errors.New("frozen record differs from AcceptedID")
		}
		root, err := bridge.DecodeRootIdentity(f.Root)
		if err != nil {
			return nil, err
		}
		r, err := jsonfile.Read[publicationRoute](filepath.Join(work, "route.json"))
		if err != nil {
			return nil, err
		}
		cut, err := r.registeredAnchor(ctx, a.Checkpoint, image.SourceAuthority(), 0)
		if err != nil {
			return nil, err
		}
		client, err := rpc.DialContext(ctx, r.Execution)
		if err != nil {
			return nil, err
		}
		defer client.Close()
		dispatcher, _ := image.RefundDispatchers()
		at := contractView{client, cut.Execution}
		if err := at.verifyBindings(ctx, r, approved.Address, dispatcher.Proxy.Account); err != nil {
			return nil, err
		}
		if err := at.verifyFinality(ctx, r.FinalityVerifier, approved, a); err != nil {
			return nil, err
		}
		historical := root.SourceDomain != post.Outbox.Identity || root.RootGlobalCount != post.Outbox.Count
		if historical || len(a.Opening.Account) != 0 || len(a.Opening.Count) != 0 || len(a.Opening.Root) != 0 {
			outbox, code, err := at.outbox(ctx, dispatcher.Proxy.Account)
			if err != nil {
				return nil, err
			}
			_, err = verifyOutboxOpening(post.ExecutionRoot, outbox, code, root, a.Opening)
			return nil, err
		}
		return nil, nil
	}
}

func (v contractView) verifyBindings(ctx context.Context, r publicationRoute, settlement, dispatcher common.Address) error {
	for _, check := range []struct {
		contract, expected common.Address
		method             abimethod.Method
	}{
		{dispatcher, r.Finality, finalityMethod},
		{r.Finality, settlement, settlementMethod},
		{r.Finality, r.FinalityVerifier, verifierMethod},
		{settlement, r.Registry, historyRegistryMethod},
	} {
		raw, err := v.call(ctx, check.contract, check.method, nil)
		if err != nil {
			return err
		}
		if check.expected == (common.Address{}) || !bytes.Equal(raw, common.LeftPadBytes(check.expected[:], common.HashLength)) {
			return fmt.Errorf("frozen route differs at %s", check.method.Signature)
		}
	}
	return nil
}

// metis-submitter builds committed Replay DA and serves immutable Prepared artifacts.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/spf13/cobra"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/cli"
	"github.com/metisl2/metis/internal/l1sync"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
)

func serve(ctx context.Context, a *da.Archive, addr, proverTokenFile string, output io.Writer) error {
	mux := http.NewServeMux()
	if err := registerProverInputs(mux, a, proverTokenFile); err != nil {
		return err
	}
	mux.HandleFunc("GET /batches", func(w http.ResponseWriter, r *http.Request) {
		var after uint64
		if value := r.URL.Query().Get("after"); value != "" {
			var err error
			after, err = strconv.ParseUint(value, 10, 64)
			if err != nil {
				http.Error(w, "invalid cursor", 400)
				return
			}
		}
		ids, err := a.List(after)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		_ = json.NewEncoder(w).Encode(ids)
	})
	mux.HandleFunc("GET /batches/{id}", func(w http.ResponseWriter, r *http.Request) {
		var id common.Hash
		if err := id.UnmarshalText([]byte(r.PathValue("id"))); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		p, err := a.Get(id)
		if err != nil {
			http.Error(w, err.Error(), 404)
			return
		}
		_ = json.NewEncoder(w).Encode(p)
	})
	mux.HandleFunc("GET /batches/{id}/blobs/{index}", func(w http.ResponseWriter, r *http.Request) {
		var id common.Hash
		i, err := strconv.ParseUint(r.PathValue("index"), 10, 32)
		if err != nil || id.UnmarshalText([]byte(r.PathValue("id"))) != nil {
			http.Error(w, "invalid blob reference", 400)
			return
		}
		b, err := a.Blob(id, uint32(i))
		if err != nil {
			http.Error(w, err.Error(), 404)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(b[:])
	})
	s := http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 30 * time.Second}
	ln, err := new(net.ListenConfig).Listen(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	if _, err = fmt.Fprintln(output, ln.Addr()); err != nil {
		_ = ln.Close()
		return err
	}
	shutdown := make(chan error, 1)
	stop := context.AfterFunc(ctx, func() {
		drain, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		shutdown <- errors.Join(s.Shutdown(drain), s.Close())
	})
	err = s.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	if !stop() {
		err = errors.Join(err, <-shutdown)
	}
	return err
}
func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	root := &cobra.Command{Use: "metis-submitter"}
	root.SetContext(ctx)
	flags := root.PersistentFlags()
	db := flags.String("archive", "", "Prepared archive directory")
	source := flags.String("network", "", "approved Genesis network directory")
	dir := flags.String("datadir", "", "jointly installed CL/EL database directory")
	prepare := &cobra.Command{Use: "prepare", Args: cobra.NoArgs}
	through := prepare.Flags().Uint64("through", 0, "last installed height to prepare")
	settlement := prepare.Flags().String("route", "", "approved Ethereum deployment and reference CL/EL endpoints")
	next := prepare.Flags().Bool("next", false, "prepare only the first batch after the current Accepted anchor")
	plain := prepare.Flags().Bool("none", false, "encode uncompressed NONE segments")
	duration := prepare.Flags().Duration("duration", time.Minute, "maximum collecting time per batch")
	prepare.RunE = func(cmd *cobra.Command, args []string) error {
		return prepareInstalled(cmd.Context(), *db, *dir, *source, *settlement, *through, *duration, !*plain, *next)
	}
	server := &cobra.Command{Use: "serve", Args: cobra.NoArgs}
	token := server.Flags().String("prover-token-file", "", "bearer token file for private prover input reads")
	addr := server.Flags().String("listen", "127.0.0.1:8080", "Prepared read API address")
	server.RunE = func(cmd *cobra.Command, _ []string) error {
		if *db == "" {
			return errors.New("archive required")
		}
		a, err := da.OpenArchive(*db, true)
		if err != nil {
			return err
		}
		defer func() { _ = a.Close() }()
		return serve(cmd.Context(), a, *addr, *token, cmd.OutOrStdout())
	}
	root.AddCommand(inputPinCommand(db), releaseInputsCommand(db, dir, source), rangeCommand(db, dir, source), prepare, server, publishCommand(source), publicationStatusCommand(), followCommand(db, source))
	cli.Execute(root)
}

func prepareInstalled(ctx context.Context, db, dir, source, settlement string, through uint64, duration time.Duration, compress, next bool) error {
	if db == "" || dir == "" || through == 0 {
		return errors.New("archive, datadir and through required")
	}
	img, err := genesis.BuildApproved(source, "contracts/out")
	if err != nil {
		return err
	}
	n, err := metisnode.OpenNode(dir, img)
	if err != nil {
		return err
	}
	defer func() { _ = n.Close() }()
	a, err := da.OpenArchive(db, false)
	if err != nil {
		return err
	}
	defer func() { _ = a.Close() }()
	domain := protocol.BlockIDDomain(img.ConsensusProfile().BlockDomain)
	target, anchor, err := settlementRoute(ctx, settlement, img, a, n.Records().InstalledHeadAt)
	if err != nil {
		return err
	}
	parent := anchor
	if !next {
		parent, err = a.CoveredHead(anchor, target, domain, n.Records().InstalledHeadAt)
		if err != nil {
			return err
		}
	}
	if through > n.Head().H {
		return errors.New("requested range is not committed")
	}
	readInstalled := func(_ context.Context, h uint64) ([]byte, error) { return n.Records().InstalledRecord(h) }
	policy := da.CollectionPolicy{Through: through, MaxWait: duration, Compress: compress, ReadInstalled: readInstalled}
	for parent.H < through {
		p, err := a.Collect(ctx, parent, target, domain, policy, readInstalled, img.ProfilesAt)
		if err != nil {
			return err
		}
		parent, err = n.Records().InstalledHeadAt(p.Manifest.EndHeight)
		if err != nil {
			return err
		}
		if err = json.NewEncoder(os.Stdout).Encode(p); err != nil {
			return err
		}
		if next {
			break
		}
	}
	return nil
}

type settlementView struct {
	da.SettlementTarget
	Network                               common.Hash
	Execution                             string
	Implementation                        common.Address
	ProxyCodeHash, ImplementationCodeHash common.Hash
	Accepted                              protocol.Head
}

func readSettlementView(ctx context.Context, route string, img *genesis.Image) (settlementView, error) {
	cut, err := l1sync.ReadCanonicalSettlement(ctx, route, img)
	if err != nil {
		return settlementView{}, err
	}
	target := da.SettlementTarget{ChainID: cut.ChainID, GenesisHash: cut.GenesisHash,
		Address: cut.Address, Instance: cut.Instance, Profile: cut.SettlementProfile}
	return settlementView{
		SettlementTarget: target,
		Network:          cut.Network, Execution: cut.Execution, Implementation: cut.Implementation,
		ProxyCodeHash: cut.ProxyCodeHash, ImplementationCodeHash: cut.ImplementationCodeHash,
		Accepted: cut.Head,
	}, nil
}

func settlementRoute(ctx context.Context, route string, img *genesis.Image, a *da.Archive, installed func(uint64) (protocol.Head, error)) (da.SettlementTarget, protocol.Head, error) {
	facts, err := readSettlementView(ctx, route, img)
	var head protocol.Head
	if err != nil {
		return da.SettlementTarget{}, head, err
	}
	v := facts.Accepted
	head, err = installed(v.H)
	if err != nil {
		return da.SettlementTarget{}, head, err
	}
	if head.H != v.H || head.E != v.E || head.BlockID != v.BlockID || head.ConsensusRoot != v.ConsensusRoot || head.ExecutionHash != v.ExecutionHash || head.ExecutionRoot != v.ExecutionRoot {
		return da.SettlementTarget{}, head, errors.New("accepted anchor differs from installed source")
	}
	return facts.SettlementTarget, head, a.Bind(facts.Network)
}

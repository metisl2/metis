package genesis

import (
	"math/big"

	"github.com/ethereum/go-ethereum/params"
)

// executionConfig is the SSZ preimage committed by the Metis Genesis header.
// Fork order is part of the encoding. An inactive fork has a zero activation.
type executionConfig struct {
	TerminalTotalDifficulty uint64
	ForkBlocks              forkBlocks
	ForkTimes               forkTimes
	BlobSchedule            blobSchedule
}

// Expand Amsterdam and its inherited forks before hashing or passing the
// configuration to geth. The activation coordinates are part of Genesis.
var initialExecutionConfig = amsterdamConfig()

func amsterdamConfig() executionConfig {
	atGenesis := forkActivation{Enabled: true}
	return executionConfig{
		ForkBlocks: forkBlocks{
			Homestead: atGenesis, EIP150: atGenesis, EIP155: atGenesis, EIP158: atGenesis,
			Byzantium: atGenesis, Constantinople: atGenesis, Petersburg: atGenesis,
			Istanbul: atGenesis, MuirGlacier: atGenesis, Berlin: atGenesis, London: atGenesis,
			ArrowGlacier: atGenesis, GrayGlacier: atGenesis,
		},
		ForkTimes: forkTimes{
			Shanghai: atGenesis, Cancun: atGenesis, Prague: atGenesis, Osaka: atGenesis, Amsterdam: atGenesis,
		},
		// geth requires both entries when Cancun and Prague activate. L2
		// starts at Amsterdam, where geth uses the Prague parameters.
		BlobSchedule: blobSchedule{
			Cancun: blobParametersFromGeth(params.DefaultCancunBlobConfig),
			Prague: blobParametersFromGeth(params.DefaultPragueBlobConfig),
		},
	}
}

type forkActivation struct {
	Enabled    bool
	Activation uint64
}

type forkBlocks struct {
	Homestead      forkActivation
	DAO            forkActivation
	EIP150         forkActivation
	EIP155         forkActivation
	EIP158         forkActivation
	Byzantium      forkActivation
	Constantinople forkActivation
	Petersburg     forkActivation
	Istanbul       forkActivation
	MuirGlacier    forkActivation
	Berlin         forkActivation
	London         forkActivation
	ArrowGlacier   forkActivation
	GrayGlacier    forkActivation
	MergeNetsplit  forkActivation
}
type forkTimes struct {
	Shanghai  forkActivation
	Cancun    forkActivation
	Prague    forkActivation
	Osaka     forkActivation
	BPO1      forkActivation
	BPO2      forkActivation
	BPO3      forkActivation
	BPO4      forkActivation
	BPO5      forkActivation
	Amsterdam forkActivation
	Bogota    forkActivation
	UBT       forkActivation // Retained as a disabled entry in the SSZ commitment.
}
type blobSchedule struct {
	Cancun, Prague blobParameters
}
type blobParameters struct {
	Target, Max, UpdateFraction uint64
}

func (a forkActivation) block() *big.Int {
	if !a.Enabled {
		return nil
	}
	return new(big.Int).SetUint64(a.Activation)
}

func (a forkActivation) timestamp() *uint64 {
	if !a.Enabled {
		return nil
	}
	return &a.Activation
}

func (c executionConfig) chainConfig(chainID uint64) *params.ChainConfig {
	b, t := c.ForkBlocks, c.ForkTimes
	return &params.ChainConfig{
		ChainID:                 new(big.Int).SetUint64(chainID),
		TerminalTotalDifficulty: new(big.Int).SetUint64(c.TerminalTotalDifficulty),
		HomesteadBlock:          b.Homestead.block(),
		DAOForkBlock:            b.DAO.block(),
		EIP150Block:             b.EIP150.block(),
		EIP155Block:             b.EIP155.block(),
		EIP158Block:             b.EIP158.block(),
		ByzantiumBlock:          b.Byzantium.block(),
		ConstantinopleBlock:     b.Constantinople.block(),
		PetersburgBlock:         b.Petersburg.block(),
		IstanbulBlock:           b.Istanbul.block(),
		MuirGlacierBlock:        b.MuirGlacier.block(),
		BerlinBlock:             b.Berlin.block(),
		LondonBlock:             b.London.block(),
		ArrowGlacierBlock:       b.ArrowGlacier.block(),
		GrayGlacierBlock:        b.GrayGlacier.block(),
		MergeNetsplitBlock:      b.MergeNetsplit.block(),
		ShanghaiTime:            t.Shanghai.timestamp(),
		CancunTime:              t.Cancun.timestamp(),
		PragueTime:              t.Prague.timestamp(),
		OsakaTime:               t.Osaka.timestamp(),
		BPO1Time:                t.BPO1.timestamp(),
		BPO2Time:                t.BPO2.timestamp(),
		BPO3Time:                t.BPO3.timestamp(),
		BPO4Time:                t.BPO4.timestamp(),
		BPO5Time:                t.BPO5.timestamp(),
		AmsterdamTime:           t.Amsterdam.timestamp(),
		BogotaTime:              t.Bogota.timestamp(),
		BlobScheduleConfig: &params.BlobScheduleConfig{
			Cancun: c.BlobSchedule.Cancun.geth(),
			Prague: c.BlobSchedule.Prague.geth(),
		},
	}
}

func blobParametersFromGeth(b *params.BlobConfig) blobParameters {
	return blobParameters{
		Target:         uint64(b.Target), // #nosec G115 -- upstream default blob counts are nonnegative.
		Max:            uint64(b.Max),    // #nosec G115 -- upstream default blob counts are nonnegative.
		UpdateFraction: b.UpdateFraction,
	}
}

func (b blobParameters) geth() *params.BlobConfig {
	return &params.BlobConfig{Target: int(b.Target), Max: int(b.Max), UpdateFraction: b.UpdateFraction} // #nosec G115 -- registered blob counts fit int.
}

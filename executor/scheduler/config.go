package scheduler

import (
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/protocol/bridge"
	"github.com/metisl2/metis/txmanager"
)

type Configuration struct {
	BalanceWarningWei                     *big.Int
	StatusFile, MetricsListen             string
	Recovery                              txmanager.RecoveryConfig
	MaxRetrySeconds                       uint32
	ReserveDirectory                      string
	DailyBudgetWei, MinBalanceWei         *big.Int
	RPC, JournalRoot, DispatcherArtifact  string
	Domain                                txmanager.Domain
	Source                                bridge.SourceDomain
	Dispatcher, FeeLedger                 common.Address
	DispatcherCodeHash                    common.Hash
	ProtocolVersion                       protocol.ProtocolVersion
	KeystoreFile, PasswordFile, KMSKeyARN string
	Indexed                               *IndexConfig
}

type Task struct {
	Call            Prepared
	AssetServiceGas uint64
}

type Cancellation struct {
	Nonce  uint64
	Intent common.Hash
}

type Permission struct {
	AllowAutoReplace, AllowRebroadcast      bool
	CumulativeBudgetWei                     *big.Int
	AcceptUnboundedDA                       bool
	DAReserveMarginWei                      *big.Int
	Cancel                                  *Cancellation
	Authorization                           common.Hash
	Expires                                 time.Time
	MaxNetworkFeeWei, FeeCapWei, TipCapWei  *big.Int
	GasLimit, MaxMessages, MaxCalldataBytes uint64
	Indexed                                 bool
	Tasks                                   []Task
}

type IndexConfig struct {
	AdditionalSources []bridge.SourceDomain
	Directory, Queue  string
	// If set, acquire missing Ethereum history before scheduling.
	Network, Contracts, EthereumRPC, BeaconURL string
	ScanLimit                                  uint64
	RetrySeconds                               uint32
	NoCodeWaitSeconds                          *uint32 `json:",omitempty"`
}

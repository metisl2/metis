package protocol

// RecoveryNotice is the unsigned §2.9.2 container in the development SSZ schema.
// Field order and Go widths define the dynamic-ssz container layout.
type RecoveryNotice struct {
	NetworkInstanceID          NetworkInstanceID
	H                          ConsensusHeight
	ParentConsensusBlockID     BlockID
	AuctionID                  Hash
	SelectionID                Hash
	SourceProtocolProfileID    ProtocolProfileID
	RecoveryRound              uint64
	NoticeTime                 uint64
	WindowStart                uint64
	RevealDeadline             uint64
	FrozenRecoveryParametersID Hash
	ReasonCode                 uint16
}

// SignedRecoveryNotice carries the original-height validator's signature bytes.
// The development schema bounds the encoding; signature authorization is separate.
type SignedRecoveryNotice struct {
	Notice                           RecoveryNotice
	OriginalHeightValidatorSignature []byte `ssz-max:"65536"`
}

type RecoveryNoticeID Hash
type RecoveryNoticeIDDomain Hash
type RecoveryNoticeSigningDomain Hash

func (n RecoveryNotice) ID(domain RecoveryNoticeIDDomain) (RecoveryNoticeID, error) {
	digest, err := n.digest(Hash(domain))
	return RecoveryNoticeID(digest), err
}

func (n RecoveryNotice) SignDigest(domain RecoveryNoticeSigningDomain) (SignDigest, error) {
	digest, err := n.digest(Hash(domain))
	return SignDigest(digest), err
}

func (n RecoveryNotice) digest(domain Hash) (Hash, error) {
	root, err := sszCodec.HashTreeRoot(&n)
	if err != nil {
		return Hash{}, err
	}
	return hashRootWithDomain(root, domain), nil
}

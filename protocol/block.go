package protocol

// HeaderRoot is the SSZ hash_tree_root of an unsigned native block header.
type HeaderRoot Hash

type BlockID Hash
type SignDigest Hash

func DeriveBlockID(root HeaderRoot) BlockID {
	return BlockID(hashRootWithDomain(Hash(root), objectDomain("METIS_BLOCK_ID")))
}

func DeriveSignDigest(root HeaderRoot) SignDigest {
	return signingDigest(root, ResultSigning)
}

func signingDigest(root HeaderRoot, purpose SigningPurpose) SignDigest {
	return SignDigest(hashRootWithDomain(Hash(root), objectDomain(purpose.String())))
}

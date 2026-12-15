// Loaded only in the isolated benchmark copy of execution-stf.
use super::*;
use alloy_primitives::map::B256Map;
use reth_trie_common::{DecodedMultiProofV2, ProofTrieNode};
use reth_trie_sparse::{LeafUpdate, RevealableSparseTrie, TrieNodeEpoch};

impl State {
    fn sparse_root(
        root: B256,
        proof: &mut [ProofTrieNode],
        mut changes: B256Map<LeafUpdate>,
    ) -> Result<Option<B256>> {
        if changes.is_empty() {
            return Ok(Some(root));
        }
        let mut trie: RevealableSparseTrie = if root == EMPTY_ROOT_HASH {
            RevealableSparseTrie::revealed_empty()
        } else {
            let mut trie: RevealableSparseTrie = Default::default();
            trie.reveal_v2_proof_nodes(proof, false)?;
            trie
        };
        // Insert before pruning so blind siblings need not be collapsed mid-update.
        let mut deletes = changes
            .extract_if(|_, v| matches!(v,LeafUpdate::Changed(bytes) if bytes.is_empty()))
            .collect();
        for changes in [&mut changes, &mut deletes] {
            let mut missing = None;
            trie.update_leaves(changes, |key, _| missing = Some(key))?;
            if let Some(key) = missing {
                println!("NEED_PROOF {root} {key}");
                return Ok(None);
            }
            ensure!(changes.is_empty(), "unapplied changes");
        }
        trie.root(TrieNodeEpoch::new(1))
            .context("blind root")
            .map(Some)
    }

    pub(super) fn sparse_post_root(&self) -> Result<Option<B256>> {
        let mut proof = DecodedMultiProofV2::from_witness_with(self.root, |hash| {
            self.nodes
                .get(hash.as_slice())
                .expect("memory db")
                .map(decode_exact)
                .transpose()
        })?;
        let mut changes = B256Map::default();
        for (&addr, update) in &self.updates {
            let value = if let Some(update) = update {
                let mut account = update.account;
                let storage = update
                    .slots
                    .iter()
                    .map(|(k, v)| {
                        let val = if v.current.is_zero() {
                            vec![]
                        } else {
                            encode(v.current)
                        };
                        (keccak256(k.to_be_bytes::<32>()), LeafUpdate::Changed(val))
                    })
                    .collect();
                let Some(root) = Self::sparse_root(
                    account.storage_root,
                    proof.storage_proofs.entry(keccak256(addr)).or_default(),
                    storage,
                )?
                else {
                    return Ok(None);
                };
                account.storage_root = root;
                encode(account)
            } else {
                if self.parent_account(addr)?.is_none() {
                    continue;
                }
                vec![]
            };
            changes.insert(keccak256(addr), LeafUpdate::Changed(value));
        }
        Self::sparse_root(self.root, &mut proof.account_proofs, changes)
    }
}

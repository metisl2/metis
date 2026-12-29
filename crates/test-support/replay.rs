//! Mutable fixture fields for tests which deliberately break V1 commitments.
use metis_protocol::normal::{Header, ResultBody};
use ssz::{Encode, SszEncoder};

pub fn wire(header: &Header, body: &ResultBody, tail: &[u8]) -> Vec<u8> {
    let mut bytes = Vec::new();
    let mut enc = SszEncoder::container(
        &mut bytes,
        Header::ssz_fixed_len() + 2 * ssz::BYTES_PER_LENGTH_OFFSET,
    );
    enc.append(header);
    enc.append(body);
    enc.append_parameterized(false, |buf| buf.extend_from_slice(tail));
    enc.finalize();
    bytes
}

/// Rebuild the commitments of a fixture after changing its auction context.
pub fn rebind_auction(body: &mut ResultBody) {
    let id = body.auction().unwrap().open(&body.context).auction_id();
    let auction = body.auction_mut().unwrap();
    auction.bid.auction_id = id.0;
    auction.bid.payload =
        metis_protocol::payload::payload_commitment(id, auction.descriptor, &[]).0;
    auction.selection.auction_id = id.0;
    auction.selection.winning_bid = auction.bid.id();
}

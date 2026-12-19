use super::*;
use windshare_relay_access::{
    blocks::{self, BlockEntry, Blocks, PAGE_ENTRIES, PageRequest, PageResult},
    usage::MAX_REPORT_BYTES,
};

fn requested_page(
    authority: &Authority<Memory, Clock>,
    node: &SigningKey,
    version: u64,
    after: Option<BlockEntry>,
) -> PageResult {
    let request = PageRequest {
        id: [23; 16],
        issuer: authority.signing.generation.issuer,
        node: node.verifying_key().to_bytes(),
        version,
        after,
    };
    let signed = trust::sign(
        blocks::BLOCKS_REQUEST_DOMAIN,
        &serde_json::to_vec(&request).unwrap(),
        node,
    );
    let response = authority.block_page(&signed).unwrap();
    assert!(serde_json::to_vec(&response).unwrap().len() <= MAX_REPORT_BYTES);
    let body = URL_SAFE_NO_PAD.decode(response.body).unwrap();
    let reply: Reply<PageResult> = serde_json::from_slice(
        trust::verify(
            blocks::BLOCKS_RESPONSE_DOMAIN,
            &body,
            &authority.signing.generation.key,
        )
        .unwrap(),
    )
    .unwrap();
    assert_eq!(reply.request, request.id);
    reply.result
}

#[test]
fn oversized_blocks_paginate_without_blocking_usage_or_status() {
    let mut authority = fixture();
    let node = SigningKey::from_bytes(&[3; 32]);
    authority.seed_node(node.verifying_key().to_bytes(), Zone::Global, "test");
    let session = authority.register("source", registration(1)).unwrap();
    let mut expected = Blocks::default();
    for i in 0..8192u16 {
        let mut id = [255; 16];
        id[..2].copy_from_slice(&i.to_be_bytes());
        authority.set_block(BlockEntry::Account(id), true).unwrap();
        expected.accounts.insert(id);
    }
    authority
        .set_block(BlockEntry::Share([91; 12]), true)
        .unwrap();
    expected.shares.insert([91; 12]);
    authority
        .set_block(BlockEntry::Account([92; 16]), true)
        .unwrap();
    expected.accounts.insert([92; 16]);
    let version = authority.block_version().unwrap();
    expected.version = version;
    assert!(
        URL_SAFE_NO_PAD
            .encode(serde_json::to_vec(&expected).unwrap())
            .len()
            > MAX_REPORT_BYTES
    );

    let usage = usage_batch(&authority, &node, session.account, 1, 1, 2, 300);
    assert_eq!(
        reply(&mut authority, &usage),
        ReportResult::UsageReceived {
            acknowledged_seq: 1,
        }
    );
    let refresh = status_batch(&authority, &node, session.account, 2);
    assert!(matches!(
        reply(&mut authority, &refresh),
        ReportResult::Status {
            sync: Some(windshare_relay_access::usage::SyncWatermarks { block_version, revocation_seq: 0 }),
            ..
        } if block_version == version
    ));

    let mut restored = Blocks {
        version,
        ..Blocks::default()
    };
    let mut after = None;
    loop {
        let PageResult::Page { entries, more } = requested_page(&authority, &node, version, after)
        else {
            panic!("unchanged version must be pageable");
        };
        assert!(entries.len() <= PAGE_ENTRIES);
        after = entries.last().copied();
        for entry in entries {
            assert!(restored.insert(entry));
        }
        if !more {
            break;
        }
    }
    assert_eq!(restored, expected);

    authority
        .set_block(BlockEntry::Share([91; 12]), false)
        .unwrap();
    assert!(matches!(
        requested_page(&authority, &node, version, after),
        PageResult::Superseded { version: next } if next == version + 1
    ));
}

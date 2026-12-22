use super::*;
use windshare_relay_core::{
    flow::{Counts, DeliveryConsumed, SettlementAck, SettlementNotice},
    identifiers::RelaySessionId,
    sessions::{MAX_OPAQUE_CIPHERTEXT_BYTES, OpaqueHeader},
};

fn join(
    host: &mut Memory,
    runtime: &mut Runtime<()>,
    f: &Fixture,
    receiver: u64,
) -> RelaySessionId {
    host.open(runtime, receiver);
    host.frame(runtime, f, receiver, "joinB64");
    let descriptor = host
        .sent
        .iter()
        .rev()
        .find(|(target, bytes)| *target == connection(receiver) && bytes.starts_with(b"WS2D"))
        .unwrap()
        .1
        .clone();
    assert_eq!(
        &descriptor[20..],
        host.stored.as_ref().unwrap().descriptor().unwrap()
    );
    RelaySessionId::new(descriptor[8..16].try_into().unwrap()).unwrap()
}

fn opaque(session: RelaySessionId, size: u32) -> Vec<u8> {
    let mut bytes = b"WS2O\x02\0\0\0".to_vec();
    bytes.extend_from_slice(session.as_bytes());
    bytes.extend_from_slice(&size.to_be_bytes());
    bytes.resize(20 + size as usize, 0xa5);
    bytes
}

fn forward(
    host: &mut Memory,
    runtime: &mut Runtime<()>,
    source: u64,
    session: RelaySessionId,
    size: u32,
) {
    runtime
        .forward(host, connection(source), opaque(session, size))
        .unwrap();
}

fn admit(host: &mut Memory, runtime: &mut Runtime<()>, f: &Fixture, session: RelaySessionId) {
    let mut bytes = f.frame("sessionAdmittedB64");
    bytes[8..16].copy_from_slice(session.as_bytes());
    control(
        runtime,
        host,
        connection(1),
        &bytes,
        windshare_relay_core::access::RegistrationDecision::Denied,
    )
    .unwrap();
}

fn consume(
    host: &mut Memory,
    runtime: &mut Runtime<()>,
    destination: u64,
    session: RelaySessionId,
    total: Counts,
) {
    let bytes = DeliveryConsumed::new(session, total).unwrap().encode();
    control(
        runtime,
        host,
        connection(destination),
        &bytes,
        windshare_relay_core::access::RegistrationDecision::Denied,
    )
    .unwrap();
}

fn grants(host: &Memory, source: u64, session: RelaySessionId) -> Counts {
    host.sent
        .iter()
        .filter(|(target, bytes)| {
            *target == connection(source)
                && bytes.starts_with(b"WS2W")
                && bytes[8..16] == *session.as_bytes()
        })
        .fold(Counts::ZERO, |total, (_, bytes)| {
            Counts::new(
                total.frames + u64::from(u32::from_be_bytes(bytes[16..20].try_into().unwrap())),
                total.encoded_bytes
                    + u64::from(u32::from_be_bytes(bytes[20..24].try_into().unwrap())),
            )
        })
}

#[test]
fn bidirectional_windows_survive_hibernation_without_sql_or_replay_credit() {
    let f = Fixture::new();
    let mut host = Memory::new(&f);
    let mut runtime = host.restore(1).unwrap();
    host.registered(&mut runtime, &f);
    let session = join(&mut host, &mut runtime, &f, 2);
    let mut writes = (host.writes, host.image_writes);
    let initial = [grants(&host, 1, session), grants(&host, 2, session)];
    assert_eq!(initial[0], config::TO_RECEIVER_DELIVERY_WINDOW);
    // The signed fixture declares 16 sender receive frames (14 ordinary), so
    // fair sharing across 7 business receivers clamps ToSender to 2 frames.
    assert_eq!(
        initial[1],
        Counts::new(2, u64::from(OpaqueHeader::MAX_ENCODED_BYTES))
    );
    let mut totals = [Counts::ZERO; 2];
    for batch in 0..12 {
        // Exercise a full-sized envelope on ToReceiver and the exact byte ceiling
        // on ToSender (MIN_ENCODED_BYTES + (MAX_ENCODED_BYTES - MIN_ENCODED_BYTES) == MAX_ENCODED_BYTES)
        // before consumption.
        let steps = [
            [1, 1],
            [
                MAX_OPAQUE_CIPHERTEXT_BYTES,
                MAX_OPAQUE_CIPHERTEXT_BYTES - OpaqueHeader::MIN_ENCODED_BYTES,
            ],
        ];
        for step_sizes in steps {
            for (index, source) in [1_u64, 2_u64].into_iter().enumerate() {
                let destination = if source == 1 { 2 } else { 1 };
                let size = step_sizes[index];
                let bytes = opaque(session, size);
                let before = host.sent.len();
                forward(&mut host, &mut runtime, source, session, size);
                assert!(host.sent[before..].contains(&(connection(destination), bytes)));
                totals[index].frames += 1;
                totals[index].encoded_bytes += u64::from(size + 20);
            }
            if totals[0].frames == 1 {
                admit(&mut host, &mut runtime, &f, session);
            }
        }
        // Unconsumed envelopes still occupy the window before consumption feedback.
        let before = [grants(&host, 1, session), grants(&host, 2, session)];
        assert_eq!((host.writes, host.image_writes), writes);
        drop(runtime);
        host.time.0 += 10;
        runtime = host.restore(u8::try_from(batch + 2).unwrap()).unwrap();
        writes = (host.writes, host.image_writes);
        assert_eq!(
            [grants(&host, 1, session), grants(&host, 2, session)],
            before
        );
        for (index, destination) in [2_u64, 1_u64].into_iter().enumerate() {
            consume(&mut host, &mut runtime, destination, session, totals[index]);
        }
        let after = [grants(&host, 1, session), grants(&host, 2, session)];
        for (index, count) in after.iter().enumerate() {
            assert_eq!(
                *count,
                Counts::new(
                    initial[index].frames + totals[index].frames,
                    initial[index].encoded_bytes + totals[index].encoded_bytes
                )
            );
        }
        for (index, destination) in [2_u64, 1_u64].into_iter().enumerate() {
            consume(&mut host, &mut runtime, destination, session, totals[index]);
        }
        assert_eq!(
            [grants(&host, 1, session), grants(&host, 2, session)],
            after
        );
        assert_eq!((host.writes, host.image_writes), writes);
    }
}

#[test]
fn stop_orders_exact_submitted_prefix_before_closing_both_destinations() {
    let f = Fixture::new();
    let mut host = Memory::new(&f);
    host.time = f.time("stop");
    host.seed = Some(f.seed("stop"));
    let mut runtime = host.restore(1).unwrap();
    host.open(&mut runtime, 99);
    host.frame(&mut runtime, &f, 99, "stopInitB64");
    host.time = f.time("");
    host.seed = Some(f.seed(""));
    host.registered(&mut runtime, &f);
    let session = join(&mut host, &mut runtime, &f, 2);
    for source in [2, 1] {
        forward(&mut host, &mut runtime, source, session, 1);
    }
    host.frame(&mut runtime, &f, 99, "stopProofB64");
    for destination in [1, 2] {
        let notice = host
            .sent
            .iter()
            .find(|(target, bytes)| {
                *target == connection(destination) && bytes.starts_with(b"WS2N")
            })
            .expect("settlement must be sent while destination is still open");
        assert_eq!(
            SettlementNotice::decode(&notice.1).unwrap().total(),
            Counts::new(1, 21)
        );
        assert!(!host.live.contains(&connection(destination)));
    }
    assert!(matches!(
        host.stored.as_ref().unwrap().record(),
        Record::Stopped(_)
    ));
    let before = host.sent.len();
    forward(&mut host, &mut runtime, 1, session, 1);
    assert!(
        !host.sent[before..]
            .iter()
            .any(|(_, bytes)| bytes.starts_with(b"WS2O"))
    );
}

#[test]
fn cancellation_settles_without_closing_the_shared_sender() {
    let f = Fixture::new();
    let mut host = Memory::new(&f);
    let mut runtime = host.restore(1).unwrap();
    host.registered(&mut runtime, &f);
    let session = join(&mut host, &mut runtime, &f, 2);
    forward(&mut host, &mut runtime, 2, session, 1);
    runtime
        .event(
            &mut host,
            Input::Cancel {
                participant: connection(2),
                session,
            },
        )
        .unwrap();
    let ack = SettlementAck::new(session, Counts::new(1, 21))
        .unwrap()
        .encode();
    control(
        &mut runtime,
        &mut host,
        connection(1),
        &ack,
        windshare_relay_core::access::RegistrationDecision::Denied,
    )
    .unwrap();
    control(
        &mut runtime,
        &mut host,
        connection(1),
        &ack,
        windshare_relay_core::access::RegistrationDecision::Denied,
    )
    .unwrap();
    assert!(host.live.contains(&connection(1)));
    let next = join(&mut host, &mut runtime, &f, 3);
    forward(&mut host, &mut runtime, 3, next, 1);
    assert!(host.sent.contains(&(connection(1), opaque(next, 1))));
}

#[test]
fn receiver_loss_and_hibernation_discard_late_ingress_without_closing_siblings() {
    let f = Fixture::new();
    let mut host = Memory::new(&f);
    let mut runtime = host.restore(1).unwrap();
    host.registered(&mut runtime, &f);
    let retired = join(&mut host, &mut runtime, &f, 2);
    let healthy = join(&mut host, &mut runtime, &f, 3);
    forward(&mut host, &mut runtime, 2, retired, 1);
    host.close(connection(2)).unwrap();
    runtime
        .event(&mut host, Input::Disconnected(connection(2)))
        .unwrap();
    let ack = SettlementAck::new(retired, Counts::new(1, 21))
        .unwrap()
        .encode();
    for boot in 1..=3 {
        if boot == 2 {
            control(
                &mut runtime,
                &mut host,
                connection(1),
                &ack,
                windshare_relay_core::access::RegistrationDecision::Denied,
            )
            .unwrap();
        }
        if boot == 3 {
            drop(runtime);
            runtime = host.restore(boot).unwrap();
        }
        let before = host.sent.len();
        let writes = (host.writes, host.image_writes);
        forward(&mut host, &mut runtime, 1, retired, 1);
        admit(&mut host, &mut runtime, &f, retired);
        assert_eq!(
            host.sent.len(),
            before,
            "discarded inputs cannot forward or grant credit"
        );
        assert_eq!((host.writes, host.image_writes), writes);
        assert!(host.live.contains(&connection(1)));
        assert!(host.live.contains(&connection(3)));
        for source in [3, 1] {
            let destination = if source == 1 { 3 } else { 1 };
            let before = host.sent.len();
            forward(&mut host, &mut runtime, source, healthy, 1);
            assert!(host.sent[before..].contains(&(connection(destination), opaque(healthy, 1))));
            consume(
                &mut host,
                &mut runtime,
                destination,
                healthy,
                Counts::new(u64::from(boot), u64::from(boot) * 21),
            );
        }
        admit(&mut host, &mut runtime, &f, healthy);
    }
}

#[test]
fn uncertain_payload_handoff_retires_only_its_destination_and_dependent_flow() {
    let f = Fixture::new();
    let mut host = Memory::new(&f);
    let mut runtime = host.restore(1).unwrap();
    host.registered(&mut runtime, &f);
    let failed = join(&mut host, &mut runtime, &f, 2);
    let healthy = join(&mut host, &mut runtime, &f, 3);
    host.fail_send = Some(connection(2));
    forward(&mut host, &mut runtime, 1, failed, 1);
    assert!(!host.live.contains(&connection(2)));
    assert!(host.live.contains(&connection(1)));
    forward(&mut host, &mut runtime, 3, healthy, 1);
    assert!(host.sent.contains(&(connection(1), opaque(healthy, 1))));
    drop(runtime);
    let mut runtime = host.restore(2).unwrap();
    forward(&mut host, &mut runtime, 1, healthy, 1);
    assert!(host.sent.contains(&(connection(3), opaque(healthy, 1))));
}

#[test]
fn lost_owner_attachment_transitions_to_grace_and_preserves_authority() {
    let f = Fixture::new();
    let mut host = Memory::new(&f);
    let mut runtime = host.restore(1).unwrap();
    host.registered(&mut runtime, &f);
    let session = join(&mut host, &mut runtime, &f, 2);
    forward(&mut host, &mut runtime, 2, session, 1);
    drop(runtime);
    host.attachments.remove(&connection(1));
    let _runtime = host.restore(2).unwrap();
    assert!(!host.live.contains(&connection(1)));
    assert!(!host.live.contains(&connection(2)));
    assert!(matches!(
        host.stored.as_ref().unwrap().record(),
        Record::Grace(_)
    ));
    assert!(host.stored.as_ref().unwrap().descriptor().is_some());
    assert_eq!(host.last_session, 1);
}

#[test]
fn malformed_or_overcredit_payloads_never_forward() {
    let f = Fixture::new();
    for oversized in [false, true] {
        let mut host = Memory::new(&f);
        let mut runtime = host.restore(1).unwrap();
        host.registered(&mut runtime, &f);
        let session = join(&mut host, &mut runtime, &f, 2);
        if !oversized {
            let granted = grants(&host, 2, session);
            for _ in 0..granted.frames {
                forward(&mut host, &mut runtime, 2, session, 1);
            }
        }
        let before = host.sent.len();
        let size = if oversized {
            OpaqueHeader::MAX_ENCODED_BYTES
        } else {
            1
        };
        forward(&mut host, &mut runtime, 2, session, size);
        assert!(!host.live.contains(&connection(2)));
        assert!(
            !host.sent[before..]
                .iter()
                .any(|(_, bytes)| bytes.starts_with(b"WS2O"))
        );
    }
}

const DEFAULT_CAPACITY_FRAMES: u64 = 256;
const DEFAULT_CAPACITY_BYTES: u64 = 16 << 20;

struct SignedShare {
    identity: Identity,
    key: ed25519_dalek::SigningKey,
    share_id: [u8; 12],
    share_instance: [u8; 16],
    pk_hash: [u8; 16],
    descriptor_digest: [u8; 32],
    resume_token_hash: [u8; 32],
    relay_bytes: [u8; 32],
    register_init: Vec<u8>,
    descriptor_upload: Vec<u8>,
    join_frame: Vec<u8>,
}

impl SignedShare {
    fn new() -> Self {
        use ed25519_dalek::SigningKey;
        use sha2::{Digest, Sha256};
        use windshare_relay_core::identifiers::ShareId;

        let key = SigningKey::from_bytes(&[7; 32]);
        let pubkey = key.verifying_key().to_bytes();
        let pk_hash: [u8; 16] = Sha256::new()
            .chain_update(b"windshare/v2 sender-key\0")
            .chain_update(pubkey)
            .finalize()[..16]
            .try_into()
            .unwrap();
        let share_id: [u8; 12] = Sha256::new()
            .chain_update(b"windshare/v2 share-id\0")
            .chain_update(pk_hash)
            .finalize()[..12]
            .try_into()
            .unwrap();
        let share_instance = [0x11_u8; 16];
        let descriptor = b"sealed-default-capacity-descriptor";
        let descriptor_digest: [u8; 32] = Sha256::digest(descriptor).into();
        let resume_token_hash = [0x22_u8; 32];
        let relay_bytes = [0x33_u8; 32];
        let identity = Identity {
            relay: RelayIdentity::new(relay_bytes).unwrap(),
            share: ShareId::new(share_id).unwrap(),
            incarnation: Incarnation::new([1; 16]).unwrap(),
        };

        let mut register_init = Vec::with_capacity(132);
        register_init.extend_from_slice(b"WS2R\x02\x00\x00\x00");
        register_init.extend_from_slice(&share_id);
        register_init.extend_from_slice(&share_instance);
        register_init.extend_from_slice(&pk_hash);
        register_init.extend_from_slice(&descriptor_digest);
        register_init.extend_from_slice(&resume_token_hash);
        register_init.extend_from_slice(&DEFAULT_CAPACITY_FRAMES.to_be_bytes());
        register_init.extend_from_slice(&DEFAULT_CAPACITY_BYTES.to_be_bytes());

        let mut descriptor_upload = Vec::with_capacity(12 + descriptor.len());
        descriptor_upload.extend_from_slice(b"WS2U\x02\x00\x00\x00");
        descriptor_upload
            .extend_from_slice(&u32::try_from(descriptor.len()).unwrap().to_be_bytes());
        descriptor_upload.extend_from_slice(descriptor);

        let mut join_frame = Vec::with_capacity(36);
        join_frame.extend_from_slice(b"WS2J\x02\x00\x00\x00");
        join_frame.extend_from_slice(&share_id);
        join_frame.extend_from_slice(&DEFAULT_CAPACITY_FRAMES.to_be_bytes());
        join_frame.extend_from_slice(&DEFAULT_CAPACITY_BYTES.to_be_bytes());

        Self {
            identity,
            key,
            share_id,
            share_instance,
            pk_hash,
            descriptor_digest,
            resume_token_hash,
            relay_bytes,
            register_init,
            descriptor_upload,
            join_frame,
        }
    }

    fn sign_challenge(&self, challenge: &[u8]) -> Vec<u8> {
        use ed25519_dalek::Signer;

        let mut preimage = Vec::new();
        preimage.extend_from_slice(b"windshare/v2 relay-register\0");
        preimage.extend_from_slice(&self.share_id);
        preimage.extend_from_slice(&self.share_instance);
        preimage.extend_from_slice(&self.pk_hash);
        preimage.extend_from_slice(&self.descriptor_digest);
        preimage.extend_from_slice(&self.resume_token_hash);
        preimage.extend_from_slice(&self.relay_bytes);
        preimage.extend_from_slice(&challenge[8..64]);
        preimage.extend_from_slice(&DEFAULT_CAPACITY_FRAMES.to_be_bytes());
        preimage.extend_from_slice(&DEFAULT_CAPACITY_BYTES.to_be_bytes());
        let signature = self.key.sign(&preimage).to_bytes();

        let mut proof = Vec::with_capacity(104);
        proof.extend_from_slice(b"WS2P\x02\x00\x00\x00");
        proof.extend_from_slice(&self.key.verifying_key().to_bytes());
        proof.extend_from_slice(&signature);
        proof
    }

    fn start(&self) -> (Memory, Runtime<()>) {
        let mut host = Memory {
            initialized: false,
            identity: self.identity,
            time: UnixMillis(1_700_000_000_000),
            seed: Some(ChallengeSeed::new([0x44; 16], [0x55; 32]).unwrap()),
            stored: None,
            last_session: 0,
            attachments: BTreeMap::new(),
            live: BTreeSet::new(),
            closes: Vec::new(),
            sent: Vec::new(),
            writes: 0,
            fail_write: None,
            failed_attachments: 0,
            image_writes: 0,
            fail_send: None,
        };
        let mut runtime = host.restore(1).unwrap();
        host.open(&mut runtime, 1);
        let grant = windshare_relay_core::access::RegistrationDecision::Granted(
            windshare_relay_core::access::Attribution::Anonymous,
        );
        control(
            &mut runtime,
            &mut host,
            connection(1),
            &self.register_init,
            grant,
        )
        .unwrap();
        let challenge = host
            .sent
            .iter()
            .rev()
            .find(|(target, bytes)| *target == connection(1) && bytes.starts_with(b"WS2Q"))
            .unwrap()
            .1
            .clone();
        let proof = self.sign_challenge(&challenge);
        control(&mut runtime, &mut host, connection(1), &proof, grant).unwrap();
        control(
            &mut runtime,
            &mut host,
            connection(1),
            &self.descriptor_upload,
            grant,
        )
        .unwrap();
        assert!(matches!(
            host.stored.as_ref().unwrap().record(),
            Record::Published(_)
        ));
        assert!(
            host.sent
                .iter()
                .any(|(_, bytes)| bytes.starts_with(b"WS2K"))
        );
        (host, runtime)
    }

    fn join(&self, host: &mut Memory, runtime: &mut Runtime<()>, receiver: u64) -> RelaySessionId {
        host.open(runtime, receiver);
        control(
            runtime,
            host,
            connection(receiver),
            &self.join_frame,
            windshare_relay_core::access::RegistrationDecision::Denied,
        )
        .unwrap();
        let descriptor = host
            .sent
            .iter()
            .rev()
            .find(|(target, bytes)| *target == connection(receiver) && bytes.starts_with(b"WS2D"))
            .unwrap()
            .1
            .clone();
        assert_eq!(
            &descriptor[20..],
            host.stored.as_ref().unwrap().descriptor().unwrap()
        );
        RelaySessionId::new(descriptor[8..16].try_into().unwrap()).unwrap()
    }

    fn join_and_idle(
        &self,
        host: &mut Memory,
        runtime: &mut Runtime<()>,
        receiver: u64,
    ) -> RelaySessionId {
        let session = self.join(host, runtime, receiver);
        assert_eq!(
            grants(host, receiver, session),
            config::TO_SENDER_DELIVERY_WINDOW,
            "receiver {receiver} ToSender window"
        );
        assert_eq!(
            grants(host, 1, session),
            config::TO_RECEIVER_DELIVERY_WINDOW,
            "receiver {receiver} ToReceiver window"
        );
        // Consume one small envelope so early receivers pin startup bytes,
        // then refill and idle with the full window held.
        let before = host.sent.len();
        forward(host, runtime, receiver, session, 1);
        assert!(host.sent[before..].contains(&(connection(1), opaque(session, 1))));
        let small = u64::from(OpaqueHeader::MIN_ENCODED_BYTES);
        consume(host, runtime, 1, session, Counts::new(1, small));
        assert_eq!(
            grants(host, receiver, session),
            Counts::new(
                config::TO_SENDER_DELIVERY_WINDOW.frames + 1,
                config::TO_SENDER_DELIVERY_WINDOW.encoded_bytes + small
            )
        );
        session
    }
}

fn admit_session(host: &mut Memory, runtime: &mut Runtime<()>, session: RelaySessionId) {
    let mut bytes = [0_u8; 16];
    bytes[..8].copy_from_slice(b"WS2M\x02\0\0\0");
    bytes[8..].copy_from_slice(session.as_bytes());
    control(
        runtime,
        host,
        connection(1),
        &bytes,
        windshare_relay_core::access::RegistrationDecision::Denied,
    )
    .unwrap();
}

fn settle_ack(
    host: &mut Memory,
    runtime: &mut Runtime<()>,
    session: RelaySessionId,
    total: Counts,
) {
    let ack = SettlementAck::new(session, total).unwrap().encode();
    control(
        runtime,
        host,
        connection(1),
        &ack,
        windshare_relay_core::access::RegistrationDecision::Denied,
    )
    .unwrap();
}

fn hibernate(host: &mut Memory, runtime: Runtime<()>, boot: u8) -> Runtime<()> {
    drop(runtime);
    host.time.0 += 10;
    host.restore(boot).unwrap()
}

#[test]
fn production_sender_issues_full_to_sender_window_and_rejects_ninth_across_hibernation() {
    let share = SignedShare::new();
    let (mut host, mut runtime) = share.start();
    let session = share.join(&mut host, &mut runtime, 2);
    let sibling = share.join(&mut host, &mut runtime, 3);
    assert_eq!(grants(&host, 2, session), config::TO_SENDER_DELIVERY_WINDOW);
    assert_eq!(
        grants(&host, 1, session),
        config::TO_RECEIVER_DELIVERY_WINDOW
    );

    for _ in 0..4 {
        let before = host.sent.len();
        forward(&mut host, &mut runtime, 2, session, 1);
        assert!(host.sent[before..].contains(&(connection(1), opaque(session, 1))));
    }
    runtime = hibernate(&mut host, runtime, 2);
    assert_eq!(grants(&host, 2, session), config::TO_SENDER_DELIVERY_WINDOW);

    // Fill all 8 frames and hit the exact single-frame byte ceiling across hibernation.
    let ceiling_payload = MAX_OPAQUE_CIPHERTEXT_BYTES - 7 * OpaqueHeader::MIN_ENCODED_BYTES;
    for size in [1, 1, 1, ceiling_payload] {
        let before = host.sent.len();
        forward(&mut host, &mut runtime, 2, session, size);
        assert!(host.sent[before..].contains(&(connection(1), opaque(session, size))));
    }
    runtime = hibernate(&mut host, runtime, 3);
    assert_eq!(grants(&host, 2, session), config::TO_SENDER_DELIVERY_WINDOW);

    let before = host.sent.len();
    forward(&mut host, &mut runtime, 2, session, 1);
    assert!(!host.live.contains(&connection(2)));
    assert!(
        !host.sent[before..]
            .iter()
            .any(|(_, bytes)| bytes.starts_with(b"WS2O"))
    );
    assert!(host.live.contains(&connection(1)));
    assert!(host.live.contains(&connection(3)));
    let before = host.sent.len();
    forward(&mut host, &mut runtime, 3, sibling, 1);
    assert!(host.sent[before..].contains(&(connection(1), opaque(sibling, 1))));
}

#[test]
fn seven_concurrent_receivers_and_settling_churn_survive_hibernation() {
    const RECEIVERS: u64 = config::MAX_RECEIVERS as u64;
    const CHURN: usize = 3;
    let small = u64::from(OpaqueHeader::MIN_ENCODED_BYTES);

    let share = SignedShare::new();
    let (mut host, mut runtime) = share.start();
    let mut receivers: Vec<_> = (2..2 + RECEIVERS)
        .map(|id| (id, share.join_and_idle(&mut host, &mut runtime, id)))
        .collect();
    assert_eq!(host.live.len(), 1 + config::MAX_RECEIVERS);
    runtime = hibernate(&mut host, runtime, 2);

    let (active_id, active_session) = receivers[0];
    let idle_before: Vec<_> = receivers[1..]
        .iter()
        .map(|&(id, session)| (id, session, grants(&host, id, session)))
        .collect();
    for seq in 2_u64..=5 {
        let before = host.sent.len();
        forward(&mut host, &mut runtime, active_id, active_session, 1);
        assert!(host.sent[before..].contains(&(connection(1), opaque(active_session, 1))));
        consume(
            &mut host,
            &mut runtime,
            1,
            active_session,
            Counts::new(seq, seq * small),
        );
        assert_eq!(
            grants(&host, active_id, active_session),
            Counts::new(
                config::TO_SENDER_DELIVERY_WINDOW.frames + seq,
                config::TO_SENDER_DELIVERY_WINDOW.encoded_bytes + seq * small
            )
        );
    }
    for (id, session, expected) in idle_before {
        assert_eq!(
            grants(&host, id, session),
            expected,
            "idle sibling {id} received unsolicited credit"
        );
    }

    // Retire 3 receivers with unacknowledged submitted frames, then hibernate
    // before admitting replacements so settling occupancy survives wake.
    let mut settling = Vec::new();
    for _ in 0..CHURN {
        let (id, session) = receivers.pop().unwrap();
        forward(&mut host, &mut runtime, id, session, 1);
        host.close(connection(id)).unwrap();
        runtime
            .event(&mut host, Input::Disconnected(connection(id)))
            .unwrap();
        let notice = host
            .sent
            .iter()
            .rev()
            .find(|(target, bytes)| {
                *target == connection(1)
                    && bytes.starts_with(b"WS2N")
                    && bytes[8..16] == *session.as_bytes()
            })
            .expect("settlement notice must be emitted for retired receiver");
        let total = SettlementNotice::decode(&notice.1).unwrap().total();
        assert_eq!(total, Counts::new(2, 2 * small));
        settling.push((session, total));
    }
    runtime = hibernate(&mut host, runtime, 3);
    assert!(host.live.contains(&connection(1)));

    for offset in 0..CHURN as u64 {
        let id = 100 + offset;
        let session = share.join(&mut host, &mut runtime, id);
        assert_eq!(
            grants(&host, id, session),
            config::TO_SENDER_DELIVERY_WINDOW,
            "replacement {id} ToSender window"
        );
        assert_eq!(
            grants(&host, 1, session),
            config::TO_RECEIVER_DELIVERY_WINDOW,
            "replacement {id} ToReceiver window"
        );
        receivers.push((id, session));
    }
    runtime = hibernate(&mut host, runtime, 4);
    for (session, total) in settling {
        settle_ack(&mut host, &mut runtime, session, total);
    }
    assert_eq!(host.live.len(), 1 + config::MAX_RECEIVERS);
    for (id, session) in receivers {
        let before = host.sent.len();
        forward(&mut host, &mut runtime, id, session, 1);
        assert!(host.sent[before..].contains(&(connection(1), opaque(session, 1))));
    }
}

#[test]
fn to_receiver_sustains_full_window_across_hibernation_and_rejects_fifteenth() {
    let share = SignedShare::new();
    let (mut host, mut runtime) = share.start();
    let session = share.join(&mut host, &mut runtime, 2);
    let window = config::TO_RECEIVER_DELIVERY_WINDOW;
    let full_payload = MAX_OPAQUE_CIPHERTEXT_BYTES;
    assert_eq!(grants(&host, 1, session), window);

    // Observe the receiver before admitting so ToReceiver stays active across wakes.
    forward(&mut host, &mut runtime, 2, session, 1);
    admit_session(&mut host, &mut runtime, session);
    let writes = (host.writes, host.image_writes);

    for index in 0..window.frames {
        let before = host.sent.len();
        forward(&mut host, &mut runtime, 1, session, full_payload);
        assert!(host.sent[before..].contains(&(connection(2), opaque(session, full_payload))));
        if index + 1 == window.frames / 2 {
            runtime = hibernate(&mut host, runtime, 2);
            assert_eq!(grants(&host, 1, session), window);
        }
    }
    runtime = hibernate(&mut host, runtime, 3);
    assert_eq!(grants(&host, 1, session), window);
    assert_eq!((host.writes, host.image_writes), writes);

    // Consuming all 14 full-sized envelopes replenishes the full window once.
    consume(&mut host, &mut runtime, 2, session, window);
    let refilled = Counts::new(window.frames * 2, window.encoded_bytes * 2);
    assert_eq!(grants(&host, 1, session), refilled);

    for _ in 0..window.frames {
        let before = host.sent.len();
        forward(&mut host, &mut runtime, 1, session, full_payload);
        assert!(host.sent[before..].contains(&(connection(2), opaque(session, full_payload))));
    }
    runtime = hibernate(&mut host, runtime, 4);
    assert_eq!(grants(&host, 1, session), refilled);
    assert_eq!((host.writes, host.image_writes), writes);

    let before = host.sent.len();
    forward(&mut host, &mut runtime, 1, session, 1);
    assert!(!host.live.contains(&connection(1)));
    assert!(
        !host.sent[before..]
            .iter()
            .any(|(_, bytes)| bytes.starts_with(b"WS2O"))
    );
}

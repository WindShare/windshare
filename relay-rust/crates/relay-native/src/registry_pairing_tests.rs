use super::*;
use futures_util::StreamExt;
use std::{collections::BTreeMap, net::SocketAddr};
use tokio::net::TcpStream;
use tokio_tungstenite::{MaybeTlsStream, connect_async, tungstenite::client::IntoClientRequest};

type Client = WebSocketStream<MaybeTlsStream<TcpStream>>;
const SENDER: &str = "/v2/pairing/sender";
const JOIN: &str = "/v2/pairing/join";
const HEADER: usize = 2;
const OP_END: usize = HEADER + size_of::<u32>();
const SLOT: usize = 3;
const ATTEMPT: usize = 16;

async fn serve(exercise: impl AsyncFnOnce(SocketAddr, Arc<Registry>)) {
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let address = listener.local_addr().unwrap();
    let (_directory, registry, _) = registry();
    let scenario = exercise(address, Arc::clone(&registry));
    timeout(
        TEST_BUDGET,
        Box::pin(
            Server {
                registry,
                origins: OriginPolicy::default(),
                sources: SourcePolicy::default(),
                limits: ConnectionLimits::default(),
                settings_path: None,
            }
            .serve(listener, scenario),
        ),
    )
    .await
    .unwrap()
    .unwrap();
}

async fn connect(address: SocketAddr, path: &str) -> Client {
    connect_async(format!("ws://{address}{path}"))
        .await
        .unwrap()
        .0
}

async fn read(ws: &mut Client) -> Vec<u8> {
    let Message::Binary(data) = ws.next().await.unwrap().unwrap() else {
        panic!("expected a binary pairing event");
    };
    data.to_vec()
}

async fn send(ws: &mut Client, frame: &[u8]) {
    ws.send(Message::binary(frame.to_vec())).await.unwrap();
}

struct Wire(BTreeMap<String, Vec<u8>>);

impl Wire {
    fn new() -> Self {
        let document: serde_json::Value = serde_json::from_str(include_str!(
            "../../../../core/testvectors/pairing-wire.json"
        ))
        .unwrap();
        Self(
            document["cases"]
                .as_array()
                .unwrap()
                .iter()
                .filter(|case| case["valid"] == true)
                .map(|case| {
                    (
                        case["name"].as_str().unwrap().to_owned(),
                        hex::decode(case["hex"].as_str().unwrap()).unwrap(),
                    )
                })
                .collect(),
        )
    }

    // Only the operation, slot, lease and attempt are generated at runtime.
    // The opaque bodies and both wire directions come from the shared corpus.
    fn replace(&mut self, names: &[&str], offset: usize, value: &[u8]) {
        for name in names {
            self.0.get_mut(*name).unwrap()[offset..offset + value.len()].copy_from_slice(value);
        }
    }

    async fn reserve(&mut self, sender: &mut Client) {
        send(sender, &self.0["reusable"]).await;
        let response = read(sender).await;
        self.replace(
            &["reserved", "activate", "renew", "resume", "release"],
            OP_END,
            &response[OP_END..],
        );
        assert_eq!(response, self.0["reserved"]);
        self.replace(
            &["join", "rejoin"],
            HEADER,
            &response[OP_END..OP_END + SLOT],
        );
    }

    async fn incoming(&mut self, sender: &mut Client, join: &mut Client) {
        send(join, &self.0["join"]).await;
        let response = read(sender).await;
        let lease_end = HEADER + self.0["reserved"].len() - OP_END;
        assert_eq!(&response[HEADER..lease_end], &self.0["reserved"][OP_END..]);
        let route = &response[HEADER..lease_end + ATTEMPT];
        self.replace(
            &[
                "incoming",
                "answer",
                "proof",
                "reconnecting",
                "supply",
                "request",
                "deliver",
                "receipt",
                "finish",
            ],
            HEADER,
            route,
        );
        self.replace(
            &["answered"],
            HEADER,
            &response[lease_end..lease_end + ATTEMPT],
        );
        self.replace(
            &["rejoin"],
            HEADER + SLOT,
            &response[lease_end..lease_end + ATTEMPT],
        );
        assert_eq!(response, self.0["incoming"]);
    }

    async fn control(&mut self, sender: &mut Client, id: u32, op: &str, reply: &str) {
        self.replace(&[op, reply], HEADER, &id.to_be_bytes());
        self.forward_control(sender, op, reply).await;
    }

    async fn forward_control(&self, ws: &mut Client, command: &str, reply: &str) {
        send(ws, &self.0[command]).await;
        assert_eq!(read(ws).await, self.0[reply]);
    }

    async fn relay(&self, from: &mut Client, to: &mut Client, command: &str, event: &str) {
        send(from, &self.0[command]).await;
        assert_eq!(read(to).await, self.0[event]);
    }
}

#[tokio::test]
async fn wire_delivery_survives_sender_and_receiver_reconnect() {
    const NEXT: u32 = 0x0102_0305;
    serve(async |address, registry| {
        let mut wire = Wire::new();
        let mut sender = connect(address, SENDER).await;
        wire.reserve(&mut sender).await;
        let mut early = connect(address, JOIN).await;
        wire.forward_control(&mut early, "join", "unavailable")
            .await;
        assert!(matches!(early.next().await, Some(Ok(Message::Close(_)))));
        wire.control(&mut sender, NEXT, "activate", "live").await;
        wire.control(&mut sender, NEXT + 1, "renew", "live").await;
        let mut join = connect(address, JOIN).await;
        wire.incoming(&mut sender, &mut join).await;
        wire.relay(&mut sender, &mut join, "answer", "answered")
            .await;
        wire.relay(&mut join, &mut sender, "prove", "proof").await;
        drop(sender);
        assert!(matches!(join.next().await, Some(Ok(Message::Close(_)))));
        let mut sender = connect(address, SENDER).await;
        wire.control(&mut sender, 1, "resume", "live").await;
        let mut join = connect(address, JOIN).await;
        wire.relay(&mut join, &mut sender, "rejoin", "reconnecting")
            .await;
        wire.relay(&mut sender, &mut join, "supply", "recoveryProof")
            .await;
        wire.relay(&mut join, &mut sender, "recover", "request")
            .await;
        wire.relay(&mut sender, &mut join, "deliver", "delivered")
            .await;
        wire.relay(&mut join, &mut sender, "acknowledge", "receipt")
            .await;
        send(&mut sender, &wire.0["finish"]).await;
        assert!(matches!(join.next().await, Some(Ok(Message::Close(_)))));
        send(&mut sender, &wire.0["deliver"]).await;
        wire.control(&mut sender, 2, "release", "released").await;
        wire.control(&mut sender, 3, "renew", "lost").await;
        assert!(registry.actors.lock().unwrap().is_empty());
    })
    .await;
}

#[tokio::test]
async fn sender_loses_access_on_device_revocation_and_joins_stay_public() {
    use crate::node::{Identity, access::Policy};
    use windshare_relay_access::{Credential, CredentialState, Digest};
    serve(async |address, registry| {
        let key = Credential {
            digest: Digest::of(b"private-device"),
            ..Identity::generate().unwrap().owner()
        };
        let mut policy = Policy {
            anonymous: false,
            credentials: vec![key],
            ..Policy::default()
        };
        let access = &registry.node.access;
        access.configure(policy.clone()).unwrap();
        let request = || {
            let mut req = format!("ws://{address}{SENDER}")
                .into_client_request()
                .unwrap();
            req.headers_mut()
                .insert("authorization", "Bearer private-device".parse().unwrap());
            req
        };
        let mut sender = connect_async(request()).await.unwrap().0;
        let mut wire = Wire::new();
        wire.reserve(&mut sender).await;
        let mut join = connect(address, JOIN).await;
        wire.forward_control(&mut join, "join", "unavailable").await;
        policy.credentials[0].state = CredentialState::Revoked { at: 1 };
        access.configure(policy).unwrap();
        assert!(
            sender
                .next()
                .await
                .is_none_or(|reply| reply.is_err() || reply.unwrap().is_close())
        );
        assert!(connect_async(request()).await.is_err());
    })
    .await;
}

#[tokio::test]
async fn invalid_or_oversized_messages_only_end_the_offending_socket() {
    use windshare_relay_pairing::{MAX_JOIN_COMMAND, MAX_SENDER_COMMAND};
    serve(async |address, _| {
        let wire = Wire::new();
        for (path, input) in [
            (SENDER, Message::binary(vec![0; MAX_SENDER_COMMAND + 1])),
            (JOIN, Message::binary(vec![0; MAX_JOIN_COMMAND + 1])),
            (JOIN, Message::text("not binary")),
            (JOIN, Message::binary(wire.0["single"].clone())),
        ] {
            let mut socket = connect(address, path).await;
            socket.send(input).await.unwrap();
            assert!(
                socket
                    .next()
                    .await
                    .is_none_or(|reply| reply.is_err() || reply.unwrap().is_close())
            );
        }
        let mut join = connect(address, JOIN).await;
        wire.forward_control(&mut join, "join", "unavailable").await;
    })
    .await;
}

use super::*;
use crate::protocol::encode;
use crate::{Activation, ActivationToken, DispatchAck, DispatchEnvelope, EntrySource, ShareIntent};
use serde::de::DeserializeOwned;
use std::{
    path::PathBuf,
    sync::{Arc, Mutex, mpsc},
    time::{Duration, Instant},
};

struct MemoryChannel {
    tx: mpsc::Sender<Vec<u8>>,
    rx: Mutex<mpsc::Receiver<Vec<u8>>>,
}

impl MemoryChannel {
    fn pair() -> (Self, Self) {
        let (a_tx, b_rx) = mpsc::channel();
        let (b_tx, a_rx) = mpsc::channel();
        (
            Self {
                tx: a_tx,
                rx: Mutex::new(a_rx),
            },
            Self {
                tx: b_tx,
                rx: Mutex::new(b_rx),
            },
        )
    }
}

impl Channel for MemoryChannel {
    fn send_encoded(&self, bytes: EncodedMessage, _deadline: Instant) -> anyhow::Result<()> {
        self.tx
            .send(bytes.to_vec())
            .map_err(|_| anyhow::anyhow!("memory channel closed"))
    }

    fn receive<T: DeserializeOwned>(&self, deadline: Instant) -> anyhow::Result<T> {
        let remaining = deadline.saturating_duration_since(Instant::now());
        let bytes = self
            .rx
            .lock()
            .unwrap()
            .recv_timeout(remaining)
            .map_err(|error| anyhow::anyhow!("memory channel receive: {error}"))?;
        crate::protocol::decode(&bytes).map_err(anyhow::Error::msg)
    }
}

#[test]
fn handoff_exchange_accepts_valid_envelope_and_propagates_post_connect_rejections() {
    let deadline = Instant::now() + Duration::from_secs(2);
    let valid_path = std::env::current_dir().unwrap().join("handoff.txt");

    // Case 1: Happy path -> Accepted + final confirmation.
    let (host_ch, child_ch) = MemoryChannel::pair();
    let expected = DispatchEnvelope {
        activation: Activation::ShareSelection(ShareIntent::new(
            EntrySource::FileManager,
            vec![valid_path.clone()],
        )),
        activation_token: ActivationToken::parse("tok-handoff"),
    };
    let receiver = std::thread::spawn(move || receive(&child_ch, deadline, || Ok(())));
    assert!(send(&host_ch, encode(&expected).unwrap(), deadline).is_ok());
    assert_eq!(receiver.join().unwrap().unwrap(), expected);

    // Case 2: Validation fails -> before_ack skipped, concrete error returned via Rejected.
    let (host_ch, child_ch) = MemoryChannel::pair();
    let invalid = DispatchEnvelope {
        activation: Activation::ShareSelection(ShareIntent::new(
            EntrySource::FileManager,
            vec![PathBuf::from("relative-only")],
        )),
        activation_token: None,
    };
    let before_ack_ran = Arc::new(Mutex::new(false));
    let flag = before_ack_ran.clone();
    let receiver = std::thread::spawn(move || {
        receive(&child_ch, deadline, move || {
            *flag.lock().unwrap() = true;
            Ok(())
        })
    });
    match send(&host_ch, encode(&invalid).unwrap(), deadline) {
        Err(SendError::Rejected(message)) => {
            assert!(
                message.contains("absolute"),
                "unexpected message: {message}"
            );
        }
        other => panic!(
            "expected cooperative rejection, got {:?}",
            other.err().map(|_| "err")
        ),
    }
    assert!(receiver.join().unwrap().is_err());
    assert!(!*before_ack_ran.lock().unwrap());

    // Case 3: before_ack (e.g. self-detach) fails -> concrete error returned via Rejected.
    let (host_ch, child_ch) = MemoryChannel::pair();
    let valid = DispatchEnvelope {
        activation: Activation::ShareSelection(ShareIntent::new(
            EntrySource::FileManager,
            vec![valid_path],
        )),
        activation_token: None,
    };
    let receiver = std::thread::spawn(move || {
        receive(&child_ch, deadline, || {
            anyhow::bail!("cannot self-detach after background threads started (threads=2)")
        })
    });
    match send(&host_ch, encode(&valid).unwrap(), deadline) {
        Err(SendError::Rejected(message)) => {
            assert!(
                message.contains("background threads"),
                "unexpected message: {message}"
            );
        }
        other => panic!(
            "expected cooperative rejection, got {:?}",
            other.err().map(|_| "err")
        ),
    }
    assert!(receiver.join().unwrap().is_err());

    // Case 4: Malformed envelope bytes -> decode error returned via Rejected.
    let (host_ch, child_ch) = MemoryChannel::pair();
    let receiver = std::thread::spawn(move || receive(&child_ch, deadline, || Ok(())));
    host_ch
        .tx
        .send(b"{\"not\":\"an envelope\"}".to_vec())
        .unwrap();
    let ack: DispatchAck = host_ch.receive(deadline).unwrap();
    match ack {
        DispatchAck::Rejected(message) => assert_ne!(message.trim(), ""),
        DispatchAck::Accepted => panic!("malformed envelope must be rejected"),
    }
    assert!(receiver.join().unwrap().is_err());

    // Case 5: Broken peer channel surfaces a Transport error with cause details.
    let (host_ch, child_ch) = MemoryChannel::pair();
    drop(child_ch);
    match send(&host_ch, encode(&valid).unwrap(), deadline) {
        Err(SendError::Transport(error)) => {
            assert!(
                error.to_string().contains("closed"),
                "unexpected transport error: {error:#}"
            );
        }
        other => panic!(
            "expected transport error, got {:?}",
            other.err().map(|_| "err")
        ),
    }
}

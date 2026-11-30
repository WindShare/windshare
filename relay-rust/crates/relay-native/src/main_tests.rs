use super::{NodeJsonFormat, USAGE, info_flag_output, listening_event};
use std::{
    io,
    sync::{Arc, Mutex, OnceLock},
};
use windshare_relay_access::build::NodeBuild;
use windshare_relay_native::{Endpoint, stun};

#[derive(Clone, Default)]
struct BufferWriter(Arc<Mutex<Vec<u8>>>);

impl io::Write for BufferWriter {
    fn write(&mut self, buf: &[u8]) -> io::Result<usize> {
        self.0.lock().unwrap().extend_from_slice(buf);
        Ok(buf.len())
    }

    fn flush(&mut self) -> io::Result<()> {
        Ok(())
    }
}

#[test]
fn node_json_format_injects_node_id_once_identity_is_known() {
    let node_id_json = Arc::new(OnceLock::new());
    let buffer = BufferWriter::default();
    let writer = buffer.clone();
    let subscriber = tracing_subscriber::fmt()
        .json()
        .event_format(NodeJsonFormat::new(Arc::clone(&node_id_json)))
        .with_writer(move || writer.clone())
        .finish();
    let dispatch = tracing::Dispatch::new(subscriber);

    tracing::dispatcher::with_default(&dispatch, || {
        tracing::info!(event = "before_identity");
        let _ = node_id_json.set(serde_json::to_string("node-abc-123").unwrap());
        tracing::info!(event = "after_identity", detail = 7);
    });

    let raw = String::from_utf8(buffer.0.lock().unwrap().clone()).unwrap();
    let lines: Vec<serde_json::Value> = raw
        .lines()
        .map(|line| serde_json::from_str(line).unwrap())
        .collect();
    assert_eq!(lines.len(), 2);
    assert!(lines[0].get("node_id").is_none());
    assert_eq!(lines[0]["fields"]["event"], "before_identity");
    assert_eq!(lines[1]["node_id"], "node-abc-123");
    assert_eq!(lines[1]["fields"]["event"], "after_identity");
    assert_eq!(lines[1]["fields"]["detail"], 7);
}

#[test]
fn info_flag_output_handles_help_and_version_flags() {
    let build = NodeBuild::from_parts(
        Some("v0.1.7"),
        "0123456789abcdef0123456789abcdef01234567",
        false,
    )
    .unwrap();
    for flag in ["--help", "-h"] {
        assert_eq!(
            info_flag_output(&[flag.to_owned()], Some(&build)).as_deref(),
            Some(USAGE)
        );
    }
    for flag in ["--version", "-V"] {
        assert_eq!(
            info_flag_output(&[flag.to_owned()], Some(&build)).as_deref(),
            Some("wsrelay v0.1.7 (0123456789abcdef0123456789abcdef01234567)")
        );
        assert_eq!(
            info_flag_output(&[flag.to_owned()], None).as_deref(),
            Some("wsrelay unstamped")
        );
    }
    assert_eq!(
        info_flag_output(
            &["--config".to_owned(), "node.json".to_owned()],
            Some(&build)
        ),
        None
    );

    let endpoint = Endpoint::parse("ws://127.0.0.1:8484/v2/ws").unwrap();
    let stun = stun::Service::bind_with_node(
        stun::Config {
            udp_addresses: Vec::new(),
            admin_address: None,
            ..stun::Config::default()
        },
        windshare_relay_native::node::Runtime::default(),
    )
    .unwrap();
    let unstamped = listening_event("127.0.0.1:8484", &endpoint, None, &stun);
    assert!(unstamped.get("build").is_none());
    let stamped = listening_event("127.0.0.1:8484", &endpoint, Some(&build), &stun);
    assert_eq!(
        stamped["build"],
        serde_json::json!({
            "release": "v0.1.7",
            "commit": "0123456789abcdef0123456789abcdef01234567"
        })
    );
}

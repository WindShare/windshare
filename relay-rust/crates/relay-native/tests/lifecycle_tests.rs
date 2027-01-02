use std::{
    path::{Path, PathBuf},
    process::{Command, Output},
};
use tokio::{net::TcpListener, sync::oneshot};
use windshare_relay_core::lifecycle::Record;
use windshare_relay_native::{ConnectionLimits, Endpoint, OriginPolicy, Server, SourcePolicy};

fn root() -> PathBuf {
    // Prefer Cargo's runtime CARGO_MANIFEST_DIR so cached test binaries reused
    // across worktrees locate the active repository root.
    std::env::var_os("CARGO_MANIFEST_DIR")
        .map_or_else(|| PathBuf::from(env!("CARGO_MANIFEST_DIR")), PathBuf::from)
        .join("../../..")
        .canonicalize()
        .unwrap()
}

fn client() -> (tempfile::TempDir, PathBuf) {
    let directory = tempfile::tempdir().unwrap();
    let binary = directory.path().join(if cfg!(windows) {
        "client.exe"
    } else {
        "client"
    });
    let output = Command::new("go")
        .current_dir(root())
        .env("GOWORK", "off")
        .args(["build", "-o"])
        .arg(&binary)
        .arg("./relay-rust/tests/_goclient")
        .output()
        .unwrap();
    success(&output);
    (directory, binary)
}

fn success(output: &Output) {
    assert!(
        output.status.success(),
        "stdout: {}\nstderr: {}",
        String::from_utf8_lossy(&output.stdout),
        String::from_utf8_lossy(&output.stderr)
    );
}

fn stopped(database: &Path) {
    let connection = rusqlite::Connection::open(database).unwrap();
    let mut query = connection
        .prepare("SELECT record, descriptor IS NULL FROM shares")
        .unwrap();
    let records = query
        .query_map([], |row| {
            Ok((row.get::<_, Vec<u8>>(0)?, row.get::<_, bool>(1)?))
        })
        .unwrap();
    let records = records.collect::<rusqlite::Result<Vec<_>>>().unwrap();
    assert_eq!(records.len(), 1);
    assert!(matches!(
        Record::decode(&records[0].0).unwrap(),
        Record::Stopped(_)
    ));
    assert!(records[0].1);
}

#[test]
fn upgrade_command_blocks_the_legacy_schema_before_host_startup() {
    let directory = tempfile::tempdir().unwrap();
    let config = directory.path().join("node.json");
    std::fs::write(
        &config,
        include_str!("../../../../deploy/wsrelay/node.example.json"),
    )
    .unwrap();
    let run = |flag: &str| {
        Command::new(env!("CARGO_BIN_EXE_relay-native"))
            .env("RUST_LOG", "info")
            .arg(flag)
            .arg(&config)
            .output()
            .unwrap()
    };
    success(&run("--check-upgrade"));
    assert_eq!(std::fs::read_dir(directory.path()).unwrap().count(), 1);

    let path = directory.path().join("relay.sqlite");
    let legacy = rusqlite::Connection::open(&path).unwrap();
    legacy.execute_batch(
        "CREATE TABLE host(singleton INTEGER PRIMARY KEY, format INTEGER, relay BLOB, generation INTEGER);
         INSERT INTO host VALUES(1, 7, zeroblob(32), 12);"
    ).unwrap();
    success(&run("--check-config"));
    let result = run("--check-upgrade");
    assert!(!result.status.success());
    let stderr = String::from_utf8(result.stderr).unwrap();
    assert!(
        stderr.contains("current=7") && stderr.contains("rebuild"),
        "{stderr}"
    );
    assert!(!directory.path().join("relay.sqlite.lock").exists());
    let row: (i64, i64) = legacy
        .query_row("SELECT format, generation FROM host", [], |r| {
            Ok((r.get(0)?, r.get(1)?))
        })
        .unwrap();
    assert_eq!(row, (7, 12));
}

const TEST_OWNER_TOKEN: &str = "native-interop-owner";

fn owner_node() -> windshare_relay_native::node::Settings {
    use windshare_relay_access::{Credential, Digest};
    use windshare_relay_native::node::{Ceiling, Identity, Settings};
    let owner = Credential {
        source: windshare_relay_access::CredentialSource::Configuration,
        digest: Digest::of(TEST_OWNER_TOKEN.as_bytes()),
        ..Identity::generate().unwrap().owner()
    };
    let mut settings = Settings {
        // Only the sender presents its key. Charging JOINs or forwarded frames
        // to the receiver would exhaust this allowance during the exchange.
        ceiling: Ceiling {
            daily_bytes: Some(8192),
            bytes_per_second: Some(1),
            ..Ceiling::default()
        },
        ..Settings::default()
    };
    settings.access.owner_principals.push(owner.principal);
    settings.access.credentials.push(owner);
    settings
}

async fn saturate_pairing(
    address: std::net::SocketAddr,
) -> Vec<tokio_tungstenite::WebSocketStream<tokio_tungstenite::MaybeTlsStream<tokio::net::TcpStream>>>
{
    use tokio_tungstenite::{connect_async, tungstenite::Error};
    let mut held = Vec::new();
    for role in ["join", "sender"] {
        let initial = held.len();
        loop {
            match connect_async(format!("ws://{address}/v2/pairing/{role}")).await {
                Ok((socket, _)) => held.push(socket),
                Err(Error::Http(reply)) if matches!(reply.status().as_u16(), 429 | 503) => break,
                _ => panic!("unexpected {role} admission"),
            }
            assert!(held.len() < 128, "unbounded pairing source pool");
        }
        assert!(held.len() > initial);
    }
    held
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn go_runtime_client_drives_native_io_and_process_restart() {
    let (directory, client) = tokio::task::spawn_blocking(client).await.unwrap();
    let database = directory.path().join("in-process.sqlite");
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let address = listener.local_addr().unwrap();
    let endpoint = format!("ws://{address}/v2/ws");
    let server = Server::open(
        Endpoint::parse(&endpoint).unwrap(),
        OriginPolicy::default(),
        SourcePolicy::default(),
        ConnectionLimits::default(),
        &database,
    )
    .unwrap()
    .configure(owner_node(), None)
    .unwrap();
    let (shutdown, ended) = oneshot::channel();
    let task = tokio::spawn(async move {
        server
            .serve(listener, async {
                let _ = ended.await;
            })
            .await
    });
    // Hold both pairing pools at the source ceiling throughout the existing
    // Go REGISTER / JOIN / transfer / STOP exchange on this same listener.
    let held = saturate_pairing(address).await;
    let helper = client.clone();
    let result = tokio::task::spawn_blocking(move || {
        Command::new(helper)
            .env("WINDSHARE_RELAY_ACCESS_KEY", TEST_OWNER_TOKEN)
            .args(["-endpoint", &endpoint])
            .output()
            .unwrap()
    })
    .await
    .unwrap();
    shutdown.send(()).unwrap();
    task.await.unwrap().unwrap();
    drop(held);
    success(&result);
    stopped(&database);

    let budget_database = directory.path().join("budget.sqlite");
    let mut exhausted = owner_node();
    exhausted.ceiling.daily_bytes = Some(0);
    let settings = serde_json::to_string(&exhausted).unwrap();
    let database = directory.path().join("process.sqlite");
    let process_database = database.clone();
    let result = tokio::task::spawn_blocking(move || {
        let budget_case = Command::new(&client)
            .arg("-binary")
            .arg(env!("CARGO_BIN_EXE_relay-native"))
            .arg("-database")
            .arg(budget_database)
            .arg("-budget-node")
            .arg(settings)
            .env("WINDSHARE_RELAY_ACCESS_KEY", TEST_OWNER_TOKEN)
            .output()
            .unwrap();
        success(&budget_case);
        Command::new(client)
            .arg("-binary")
            .arg(env!("CARGO_BIN_EXE_relay-native"))
            .arg("-database")
            .arg(process_database)
            .output()
            .unwrap()
    })
    .await
    .unwrap();
    success(&result);
    stopped(&database);
}

#[tokio::test]
async fn shutdown_joins_connected_sockets_and_incomplete_upgrades() {
    use futures_util::StreamExt;
    use std::time::Duration;
    use tokio::{io::AsyncReadExt, net::TcpStream, time::timeout};

    const SHUTDOWN_BUDGET: Duration = Duration::from_secs(3);
    let directory = tempfile::tempdir().unwrap();
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let address = listener.local_addr().unwrap();
    let endpoint = format!("ws://{address}/v2/ws");
    let server = Server::open(
        Endpoint::parse(&endpoint).unwrap(),
        OriginPolicy::default(),
        SourcePolicy::default(),
        ConnectionLimits::default(),
        &directory.path().join("shutdown.sqlite"),
    )
    .unwrap()
    .configure(windshare_relay_native::node::Settings::default(), None)
    .unwrap();
    let (shutdown, ended) = oneshot::channel();
    let task = tokio::spawn(async move {
        server
            .serve(listener, async {
                let _ = ended.await;
            })
            .await
    });
    let (mut socket, _) =
        tokio_tungstenite::connect_async(format!("{endpoint}?share_id=AQEBAQEBAQEBAQEB"))
            .await
            .unwrap();
    let mut upgrading = TcpStream::connect(address).await.unwrap();
    shutdown.send(()).unwrap();
    timeout(SHUTDOWN_BUDGET, task)
        .await
        .unwrap()
        .unwrap()
        .unwrap();
    assert!(
        timeout(SHUTDOWN_BUDGET, socket.next())
            .await
            .unwrap()
            .is_none_or(|value| value.is_err())
    );
    let mut byte = [0; 1];
    let received = timeout(SHUTDOWN_BUDGET, upgrading.read(&mut byte))
        .await
        .unwrap();
    assert!(received.is_err() || received.unwrap() == 0);
}

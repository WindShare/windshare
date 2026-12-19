use super::*;
use std::time::Duration;

const FAST_FAILURE_BUDGET: Duration = Duration::from_secs(2);

#[test]
fn handoff_reports_exit_before_connection_even_on_success() {
    let scope = Scope::current().unwrap();
    for code in [0, 23] {
        let endpoint = uuid::Uuid::new_v4().to_string();
        let pipe = Pipe::listen(&scope.dispatch_pipe(&endpoint).unwrap(), &scope.sid).unwrap();
        let envelope = crate::protocol::encode(&DispatchEnvelope {
            activation: Activation::ShowWindow,
            activation_token: None,
        })
        .unwrap();
        let child = Command::new("cmd.exe")
            .args(["/D", "/C", "exit"])
            .arg(code.to_string())
            .creation_flags(CREATE_NO_WINDOW)
            .spawn()
            .unwrap();
        let started = Instant::now();
        let error = handoff_to_child(&pipe, child, envelope).unwrap_err();
        let elapsed = started.elapsed();
        let exit = error.downcast::<EarlyDispatcherExit>().unwrap();
        assert_eq!(exit.status.code(), Some(code));
        assert!(
            elapsed < FAST_FAILURE_BUDGET,
            "exit {code} took {elapsed:?}"
        );
    }
}

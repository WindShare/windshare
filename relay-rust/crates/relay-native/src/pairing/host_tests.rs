use super::*;
use crate::test_support::LOCAL_SOURCE;
use tokio::time::timeout;

#[tokio::test(start_paused = true)]
async fn idle_peers_close_in_order_and_only_disconnect_refunds_their_socket() {
    let host = Host::new(1);
    let access = access::Service::default();
    let open = |id, role| host.open(Socket(id), role, LOCAL_SOURCE, &access);
    let mut join = open(1, Endpoint::Join).unwrap();
    let mut sender = open(2, Endpoint::Sender(None)).unwrap();
    let exercise = async {
        assert!(join.inbox.recv().await.is_none());
        assert!(sender.inbox.recv().await.is_none());
        assert!(matches!(
            open(3, Endpoint::Join),
            Err(Error::Connection(Denial::Capacity))
        ));
        drop(join);
        drop(sender);
        drop(open(4, Endpoint::Join).unwrap());
        let mut next = open(5, Endpoint::Sender(None)).unwrap();
        assert!(next.inbox.recv().await.is_none());
        drop(next);
    };
    tokio::select! {
        () = host.maintain() => panic!("unexpected exit"),
        result = timeout(Duration::from_mins(1), exercise) => result.unwrap(),
    }
}

#[test]
fn dropping_a_pending_upgrade_releases_kernel_and_transport_capacity() {
    let host = Host::new(1);
    let access = access::Service::default();
    let open = |id| host.open(Socket(id), Endpoint::Join, LOCAL_SOURCE, &access);
    // Exercise more consecutive cancellations than the source occupancy limit.
    for id in 1..=20 {
        drop(open(id).unwrap());
    }
    let shard = host.shard.get().unwrap();
    let state = shard.lock().unwrap();
    assert!(state.service.is_idle());
    assert!(state.writers.is_empty());
    drop(state);
}

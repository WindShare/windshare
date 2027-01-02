use super::{Endpoint, Session, grant};
use crate::node::access;
use anyhow::{Result, anyhow, ensure};
use windshare_relay_pairing::{Command, Error};

impl Session {
    pub(super) fn check_access(&self, access: &access::Service) -> Result<()> {
        if let Endpoint::Sender(key) = self.endpoint {
            let mut state = self.shard.lock().expect("pairing shard");
            let now = state.clock.now();
            let fresh = grant(access, key, now, self.id).map_err(failure)?;
            state
                .service
                .refresh(now, self.id, fresh)
                .map_err(failure)?;
        }
        Ok(())
    }

    pub(super) fn command(&self, bytes: &[u8], access: &access::Service) -> Result<()> {
        let command = Command::prepare(bytes, getrandom::fill)
            .map_err(|reason| anyhow!("pairing command refused: {reason:?}"))?;
        let mut state = self.shard.lock().expect("pairing shard");
        let id = self.id;
        ensure!(state.writers.contains_key(&id), "pairing socket closing");
        let now = state.clock.now();
        if let Endpoint::Sender(key) = self.endpoint {
            let fresh = grant(access, key, now, id).map_err(failure)?;
            state.service.refresh(now, id, fresh).map_err(failure)?;
        }
        let result = match command.dispatch(&mut state.service, now, id) {
            Ok(Some(frame)) => {
                state.dispatch(frame);
                Ok(())
            }
            Ok(None) => Ok(()),
            Err(Error::Backpressure(target)) if target != id => {
                tracing::debug!(event = "pairing_slow_join", ?id, ?target);
                state.writers.remove(&target);
                Ok(())
            }
            Err(reason) => Err(reason),
        };
        state.close_pending();
        drop(state);
        result.map_err(failure)
    }
}

fn failure(reason: Error) -> anyhow::Error {
    anyhow!("pairing command refused: {reason:?}")
}

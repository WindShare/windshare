use super::state::{Activation, Plan, Redemption, State};
use std::{fmt::Write as _, time::SystemTime};
use windshare_host::{RedemptionStatus, SuperSharePlan};

const KEY_BYTES: usize = 16;

// Keep the secret and its retry identity outside the diagnostic State snapshot.
#[derive(Default)]
pub(super) struct RedeemFlow {
    retry: Option<(String, String)>,
    phase: Phase,
}

#[derive(Default)]
enum Phase {
    #[default]
    Ready,
    Pending(String),
    Invalid,
    Unavailable,
    RateLimited(u32),
}

pub(super) fn normalized(raw: &str) -> String {
    let compact: String = raw
        .chars()
        .filter(|c| !c.is_whitespace() && *c != '-')
        .map(|c| match c.to_ascii_uppercase() {
            'I' | 'L' => '1',
            'O' => '0',
            other => other,
        })
        .collect();
    if compact.len() == 18 && compact.starts_with("WS") {
        compact[2..].to_owned()
    } else {
        compact
    }
}

impl RedeemFlow {
    pub fn status(&self, state: State) -> Redemption {
        if state.has_long_term() {
            return Redemption::AlreadyLongTerm;
        }
        match self.phase {
            Phase::Ready => Redemption::Ready,
            Phase::Pending(_) => Redemption::Checking,
            Phase::Invalid => Redemption::Invalid,
            Phase::Unavailable => Redemption::Unavailable,
            Phase::RateLimited(retry_after_seconds) => Redemption::RateLimited {
                retry_after_seconds,
            },
        }
    }

    pub fn start(&mut self, id: Option<String>) {
        self.phase = id.map_or(Phase::Unavailable, Phase::Pending);
    }

    pub fn pending_id(&self) -> Option<&str> {
        match &self.phase {
            Phase::Pending(id) => Some(id),
            _ => None,
        }
    }

    pub fn can_edit(&self, state: State) -> bool {
        !matches!(
            self.status(state),
            Redemption::Checking | Redemption::AlreadyLongTerm
        )
    }

    pub fn changed(&mut self, state: State) {
        if !self.can_edit(state) {
            return;
        }
        // Keep the pending retry identity across intermediate edits (such as
        // backspace-and-retype or delete-and-repaste) so retrying the same code
        // still replays idempotently; submitting a different code rotates it in `key`.
        self.phase = Phase::Ready;
    }

    pub fn key(&mut self, code: &str) -> Result<String, getrandom::Error> {
        if let Some((previous, key)) = &self.retry
            && code == previous
        {
            return Ok(key.clone());
        }
        let mut bytes = [0; KEY_BYTES];
        getrandom::fill(&mut bytes)?;
        let mut key = String::with_capacity(KEY_BYTES * 2);
        for byte in bytes {
            write!(key, "{byte:02x}").expect("writing to a String");
        }
        self.retry = Some((code.to_owned(), key.clone()));
        Ok(key)
    }

    pub fn finish(
        &mut self,
        id: &str,
        status: RedemptionStatus,
        state: &mut State,
        now: SystemTime,
    ) -> Option<Activation> {
        if self.pending_id() != Some(id) {
            return None;
        }
        self.phase = match status {
            RedemptionStatus::Succeeded { plan } => {
                self.retry = None;
                self.phase = Phase::Ready;
                let plan = match plan {
                    SuperSharePlan::Month => Plan::Month,
                    SuperSharePlan::LongTerm => Plan::LongTerm,
                };
                return Some(state.redeem(plan, now));
            }
            RedemptionStatus::Invalid => {
                self.retry = None;
                Phase::Invalid
            }
            RedemptionStatus::RateLimited {
                retry_after_seconds,
            } => Phase::RateLimited(retry_after_seconds),
            RedemptionStatus::Unavailable => Phase::Unavailable,
            RedemptionStatus::Running => return None,
        };
        None
    }
}

#[cfg(test)]
#[path = "redeem_flow_tests.rs"]
mod tests;

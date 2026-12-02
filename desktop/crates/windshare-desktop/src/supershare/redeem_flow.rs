use super::state::{Activation, Page, Plan, Redemption, State};
use std::{fmt::Write as _, time::SystemTime};
use windshare_host::{RedemptionStatus, SuperSharePlan};

const KEY_BYTES: usize = 16;
const CODE_LENGTH: usize = 16;
const CODE_PREFIX: &str = "WS";
const PREFIXED_CODE_LENGTH: usize = CODE_PREFIX.len() + CODE_LENGTH;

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

const fn is_code_separator(ch: char) -> bool {
    // Match ECMAScript `/[\s-]/gu` in `services/donations/src/supershare/code.ts`,
    // including UTF-8 BOM (U+FEFF) and excluding U+0085 (NEL).
    ch == '-' || ch == '\u{feff}' || (ch.is_whitespace() && ch != '\u{0085}')
}

pub(super) fn canonical_code(raw: &str) -> Option<String> {
    let mut compact = String::with_capacity(PREFIXED_CODE_LENGTH);
    for ch in raw.chars() {
        if is_code_separator(ch) {
            continue;
        }
        if !ch.is_ascii_alphanumeric() || compact.len() == PREFIXED_CODE_LENGTH {
            return None;
        }
        let mapped = match ch.to_ascii_uppercase() {
            'I' | 'L' => '1',
            'O' => '0',
            'U' => return None,
            other => other,
        };
        compact.push(mapped);
    }
    let code = if compact.len() == PREFIXED_CODE_LENGTH && compact.starts_with(CODE_PREFIX) {
        &compact[CODE_PREFIX.len()..]
    } else {
        compact.as_str()
    };
    (code.len() == CODE_LENGTH).then(|| code.to_owned())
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

    pub fn reject_invalid(&mut self) {
        // Keep any prior retry identity intact so a local typo or mispaste after
        // a transient failure does not break idempotent replay of the valid code.
        self.phase = Phase::Invalid;
    }

    pub fn pending_id(&self) -> Option<&str> {
        match &self.phase {
            Phase::Pending(id) => Some(id),
            _ => None,
        }
    }

    pub fn is_checking(&self, state: State) -> bool {
        matches!(self.status(state), Redemption::Checking)
    }

    pub fn enter(&self, state: &mut State) {
        // Keep an in-flight network redemption visible across navigation instead of
        // hiding its progress behind the activated status page.
        if self.is_checking(*state) {
            if !matches!(state.page, Page::Redeem { .. }) {
                state.page = Page::Redeem {
                    plan: state.page.plan(),
                };
            }
            return;
        }
        state.enter();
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

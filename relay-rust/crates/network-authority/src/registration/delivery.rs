use super::RegistrationAttempt;
use std::{cell::RefCell, collections::BTreeMap, rc::Rc};

// All transactions on the same authority share one set of live provider calls.
// A dropped call cannot commit a delivery, so it must not leave a durable lock.
#[derive(Clone, Default)]
pub struct RegistrationSends(Rc<RefCell<BTreeMap<RegistrationAttempt, usize>>>);

impl RegistrationSends {
    pub(crate) fn begin(&self, attempt: RegistrationAttempt) -> RegistrationSend {
        *self.0.borrow_mut().entry(attempt).or_default() += 1;
        RegistrationSend {
            attempt,
            sends: self.clone(),
        }
    }

    pub(crate) fn contains(&self, attempt: RegistrationAttempt) -> bool {
        self.0.borrow().contains_key(&attempt)
    }
}

pub struct RegistrationSend {
    pub(crate) attempt: RegistrationAttempt,
    sends: RegistrationSends,
}

impl Drop for RegistrationSend {
    fn drop(&mut self) {
        // Two resends can complete out of order. Neither can release the other.
        let mut sends = self.sends.0.borrow_mut();
        if let Some(count) = sends.get_mut(&self.attempt) {
            *count -= 1;
            if *count == 0 {
                sends.remove(&self.attempt);
            }
        }
    }
}

//! A hibernating host replaces only the rows changed by a transition.
//! Native listeners never need a log of old sources or disconnected sockets.
use alloc::collections::BTreeSet;

pub struct Dirty<K>(BTreeSet<K>);

impl<K> Default for Dirty<K> {
    fn default() -> Self {
        Self(BTreeSet::new())
    }
}

impl<K: Ord> Dirty<K> {
    pub(crate) fn mark(&mut self, key: K) {
        if cfg!(any(test, feature = "hibernation")) {
            self.0.insert(key);
        }
    }

    pub(crate) fn forget(&mut self, key: &K) {
        if cfg!(any(test, feature = "hibernation")) {
            self.0.remove(key);
        }
    }

    #[cfg(any(test, feature = "hibernation"))]
    pub(crate) fn take(&mut self) -> BTreeSet<K> {
        core::mem::take(&mut self.0)
    }
}

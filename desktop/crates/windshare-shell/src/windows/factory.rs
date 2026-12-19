// windows::implement generates these patterns in COM vtables.
#![allow(clippy::ref_as_ptr, clippy::inline_always)]

use std::{
    ffi::c_void,
    sync::{Mutex, MutexGuard, PoisonError},
};
use windows::{
    Win32::{
        Foundation::{
            CLASS_E_CLASSNOTAVAILABLE, CLASS_E_NOAGGREGATION, E_POINTER, E_UNEXPECTED, S_FALSE,
            S_OK,
        },
        System::Com::{IClassFactory, IClassFactory_Impl},
        UI::Shell::IExplorerCommand,
    },
    core::{BOOL, GUID, HRESULT, IUnknown, Interface, Ref, implement},
};

struct ServerLifetime {
    objects: usize,
    locks: usize,
}

// An unmatched unlock must never release an object. The unload decision needs
// a single snapshot of both counts, even across COM apartments.
fn server() -> MutexGuard<'static, ServerLifetime> {
    static SERVER: Mutex<ServerLifetime> = Mutex::new(ServerLifetime {
        objects: 0,
        locks: 0,
    });
    SERVER.lock().unwrap_or_else(PoisonError::into_inner)
}

pub(super) struct ObjectLifetime(());

impl ObjectLifetime {
    pub(super) fn new() -> Self {
        server().objects += 1;
        Self(())
    }
}

impl Drop for ObjectLifetime {
    fn drop(&mut self) {
        server().objects -= 1;
    }
}

#[implement(IClassFactory)]
struct Factory {
    _lifetime: ObjectLifetime,
}
impl IClassFactory_Impl for Factory_Impl {
    fn CreateInstance(
        &self,
        outer: Ref<IUnknown>,
        iid: *const GUID,
        object: *mut *mut c_void,
    ) -> windows::core::Result<()> {
        if object.is_null() {
            return Err(E_POINTER.into());
        }
        // SAFETY: COM supplies writable output even when we reject aggregation.
        unsafe { object.write(std::ptr::null_mut()) };
        if iid.is_null() {
            return Err(E_POINTER.into());
        }
        if outer.is_some() {
            return Err(CLASS_E_NOAGGREGATION.into());
        }
        let command: IExplorerCommand = super::command::ShareCommand::new().into();
        // SAFETY: COM supplies valid IID/output pointers, checked for null above.
        unsafe { command.query(iid, object).ok() }
    }
    fn LockServer(&self, lock: BOOL) -> windows::core::Result<()> {
        let mut state = server();
        let next = if lock.as_bool() {
            state.locks.checked_add(1)
        } else {
            state.locks.checked_sub(1)
        };
        if let Some(locks) = next {
            state.locks = locks;
            return Ok(());
        }
        drop(state);
        tracing::warn!(
            event = "shell.server_lock_rejected",
            pid = std::process::id(),
            lock = lock.as_bool(),
        );
        Err(E_UNEXPECTED.into())
    }
}

/// # Safety
/// Non-null class and interface IDs must be readable. A non-null output must be writable.
#[unsafe(no_mangle)]
pub unsafe extern "system" fn DllGetClassObject(
    class: *const GUID,
    iid: *const GUID,
    object: *mut *mut c_void,
) -> HRESULT {
    if object.is_null() {
        return E_POINTER;
    }
    // SAFETY: The output is writable and each GUID is checked before use.
    unsafe {
        object.write(std::ptr::null_mut());
        if class.is_null() || iid.is_null() {
            return E_POINTER;
        }
        if *class != GUID::from_u128(super::command_clsid()) {
            return CLASS_E_CLASSNOTAVAILABLE;
        }
        let factory: IClassFactory = Factory {
            _lifetime: ObjectLifetime::new(),
        }
        .into();
        factory.query(iid, object)
    }
}

#[unsafe(no_mangle)]
pub extern "system" fn DllCanUnloadNow() -> HRESULT {
    let state = server();
    if state.objects == 0 && state.locks == 0 {
        S_OK
    } else {
        S_FALSE
    }
}

#[cfg(test)]
#[path = "factory_tests.rs"]
mod tests;

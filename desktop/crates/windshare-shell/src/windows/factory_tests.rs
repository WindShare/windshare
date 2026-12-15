use super::*;
use std::ptr;
use windows::{Win32::Foundation::E_NOINTERFACE, core::Type};

fn get_factory() -> IClassFactory {
    let class = GUID::from_u128(super::super::command_clsid());
    let mut output = ptr::null_mut();
    // SAFETY: The factory IID selects the interface that takes ownership on success.
    unsafe {
        DllGetClassObject(&raw const class, &IClassFactory::IID, &raw mut output)
            .ok()
            .unwrap();
        IClassFactory::from_abi(output).unwrap()
    }
}

#[test]
fn invalid_class_request_clears_the_output() {
    let mut output = ptr::dangling_mut();
    // SAFETY: The null class is rejected, and output is writable.
    let status = unsafe { DllGetClassObject(ptr::null(), &IClassFactory::IID, &raw mut output) };
    assert_eq!(status, E_POINTER);
    assert!(output.is_null());
}

fn check_rejected_requests(factory: &IClassFactory) {
    // The high-level binding pre-clears the output, masking errors at the ABI boundary.
    let create = factory.vtable().CreateInstance;
    let this = factory.as_raw();
    for (outer, iid, expected) in [
        (this, ptr::from_ref(&IUnknown::IID), CLASS_E_NOAGGREGATION),
        (ptr::null_mut(), ptr::null(), E_POINTER),
        (
            ptr::null_mut(),
            ptr::from_ref(&IClassFactory::IID),
            E_NOINTERFACE,
        ),
    ] {
        let mut output = ptr::dangling_mut();
        // SAFETY: The factory stays alive and all non-null input pointers are valid.
        let status = unsafe { create(this, outer, iid, &raw mut output) };
        assert_eq!(status, expected);
        assert!(output.is_null(), "{status:?}");
    }
}

#[test]
fn server_locks_and_live_objects_independently_prevent_unloading() {
    // The DLL has one process-wide lifetime, so exercise its full cycle in one test.
    let factory = get_factory();
    check_rejected_requests(&factory);
    // SAFETY: The interfaces stay in the calling thread and own their references.
    unsafe {
        assert_eq!(factory.LockServer(false).unwrap_err().code(), E_UNEXPECTED);
        assert_eq!(DllCanUnloadNow(), S_FALSE);
        factory.LockServer(true).unwrap();
        factory.LockServer(true).unwrap();
        factory.LockServer(false).unwrap();
        drop(factory);
        assert_eq!(DllCanUnloadNow(), S_FALSE);

        let factory = get_factory();
        factory.LockServer(false).unwrap();
        let command: IExplorerCommand = factory.CreateInstance(None).unwrap();
        drop(factory);
        assert_eq!(DllCanUnloadNow(), S_FALSE);
        drop(command);
        assert_eq!(DllCanUnloadNow(), S_OK);
    }
}

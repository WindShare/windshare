use libloading::Library;
use std::{error::Error, io, path::Path, ptr};
use windows::{
    Win32::{
        System::Com::{
            COINIT_APARTMENTTHREADED, CoInitializeEx, CoUninitialize, IClassFactory,
            LPFNGETCLASSOBJECT,
        },
        UI::Shell::IExplorerCommand,
    },
    core::{GUID, Interface, Type},
};

pub fn check(path: &Path, clsid: &str) -> io::Result<()> {
    let class = GUID::try_from(clsid)?;
    // SAFETY: The dedicated worker owns this thread's apartment. Explorer uses STA.
    unsafe { CoInitializeEx(None, COINIT_APARTMENTTHREADED).ok()? };
    let result = create_command(path, &class);
    // SAFETY: Initialization succeeded and all interfaces were released in create_command.
    unsafe { CoUninitialize() };
    result
}

fn create_command(path: &Path, class: &GUID) -> io::Result<()> {
    // COM activation by CLSID would exercise the still-registered previous generation.
    // SAFETY: Setup supplies a native sibling DLL. Keep it mapped until both the
    // command and its factory have released their references to its vtables.
    let library = unsafe { Library::new(path) }.map_err(loader_error)?;
    // SAFETY: DllGetClassObject is the COM server export with this Windows ABI.
    let get_class = unsafe { library.get::<LPFNGETCLASSOBJECT>(b"DllGetClassObject\0") }
        .map_err(loader_error)?
        .ok_or(io::ErrorKind::InvalidData)?;
    let mut raw = ptr::null_mut();
    // SAFETY: Both GUIDs and the output slot are valid. Successful calls transfer
    // one factory reference, and from_abi rejects a null interface.
    let factory = unsafe {
        get_class(class, &IClassFactory::IID, &raw mut raw).ok()?;
        IClassFactory::from_abi(raw)?
    };
    // SAFETY: No aggregation. The returned command is scoped to this apartment.
    let _command: IExplorerCommand = unsafe { factory.CreateInstance(None)? };
    Ok(())
}

fn loader_error(error: libloading::Error) -> io::Error {
    error
        .source()
        .and_then(|source| source.downcast_ref::<io::Error>())
        .and_then(io::Error::raw_os_error)
        .map_or_else(|| io::Error::other(error), io::Error::from_raw_os_error)
}

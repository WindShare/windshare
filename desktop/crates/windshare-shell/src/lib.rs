#[cfg(target_os = "linux")]
pub mod linux;
#[cfg(windows)]
mod windows;

#[cfg(windows)]
pub use windows::command_clsid;

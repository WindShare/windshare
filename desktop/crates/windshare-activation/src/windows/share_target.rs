use super::{
    Scope,
    installation::share_owner_executable,
    provenance::{AcquisitionContext, Provenance, SAVE_LOCALLY},
};
use crate::{Activation, EntrySource, IntentId, MAX_SELECTED_ROOTS, ShareIntent};
use std::{
    process::ExitCode,
    time::{Duration, Instant},
};
use windows::{
    ApplicationModel::{
        Activation::{ActivationKind, IShareTargetActivatedEventArgs},
        AppInstance,
        DataTransfer::{ShareTarget::ShareOperation, StandardDataFormats},
        Package,
    },
    Win32::System::WinRT::RO_INIT_MULTITHREADED,
    core::{Interface, RuntimeType},
};
use windows_future::{AsyncStatus, IAsyncOperation};

const ACQUISITION_TIMEOUT: Duration = Duration::from_secs(30);
const ACQUISITION_POLL: Duration = Duration::from_millis(20);

#[cfg(test)]
#[path = "share_target_tests.rs"]
mod tests;

/// A share target owns the process through acquisition and handoff. Only a
/// non-share launch returns `None` to continue normal startup.
///
/// # Errors
/// Returns failures that still need a local reporter. When Windows accepts
/// the error, the process must exit unsuccessfully without a second dialog.
pub fn handle_activation() -> anyhow::Result<Option<ExitCode>> {
    std::thread::Builder::new()
        .name("windshare-share-target".into())
        .spawn(handle_on_mta)?
        .join()
        .map_err(|_| anyhow::anyhow!("Windows share acquisition failed"))?
}

fn handle_on_mta() -> anyhow::Result<Option<ExitCode>> {
    let _apartment = super::handles::Apartment::new(RO_INIT_MULTITHREADED)?;
    tracing::info!(event = "activation.inspecting_system_arguments");
    if Package::Current().is_err() {
        return Ok(None);
    }
    let Ok(arguments) = AppInstance::GetActivatedEventArgs() else {
        return Ok(None);
    };
    let kind = arguments.Kind()?;
    tracing::info!(event = "activation.system_arguments", kind = kind.0);
    if kind != ActivationKind::ShareTarget {
        return Ok(None);
    }
    let intent_id = IntentId::new();
    let operation = arguments
        .cast::<IShareTargetActivatedEventArgs>()?
        .ShareOperation()?;
    operation.ReportStarted()?;
    let result = acquire_and_handoff(&operation, intent_id);
    finish_share(intent_id, result, |message| {
        operation.ReportError(&message.into())
    })
    .map(Some)
}

fn finish_share(
    intent_id: IntentId,
    result: anyhow::Result<()>,
    report_error: impl FnOnce(&str) -> windows::core::Result<()>,
) -> anyhow::Result<ExitCode> {
    let Err(error) = result else {
        return Ok(ExitCode::SUCCESS);
    };
    let report = report_error(&format!("{error:#}"));
    tracing::error!(event = "activation.system_share_failed", %intent_id, %error,
        os_error = error.downcast_ref::<std::io::Error>().and_then(std::io::Error::raw_os_error),
        reported = report.is_ok(), report_error = ?report.as_ref().err());
    report.map(|()| ExitCode::FAILURE).map_err(|_| error)
}

fn acquire_and_handoff(operation: &ShareOperation, intent_id: IntentId) -> anyhow::Result<()> {
    let started = Instant::now();
    let deadline = started + ACQUISITION_TIMEOUT;
    let data = operation.Data()?;
    anyhow::ensure!(
        data.Contains(&StandardDataFormats::StorageItems()?)?,
        "{SAVE_LOCALLY}"
    );
    let items = wait(&data.GetStorageItemsAsync()?, deadline)?;
    let count = items.Size()?;
    anyhow::ensure!(
        count > 0 && count as usize <= MAX_SELECTED_ROOTS,
        "Select between 1 and {MAX_SELECTED_ROOTS} local files or folders."
    );
    let provenance = Provenance::new();
    let item_count = count as usize;
    let mut roots = Vec::with_capacity(item_count);
    for index in 0..count {
        let context = AcquisitionContext {
            intent_id,
            item_index: index as usize,
            item_count,
        };
        roots.push(provenance.acquire(&items.GetAt(index)?, deadline, context)?);
    }
    let intent = ShareIntent::with_id(intent_id, EntrySource::ShareTarget, roots);
    intent.validate()?;
    // Every source is independently owned by the user's filesystem. No stream,
    // broker lease, temporary copy, or source-process object remains necessary.
    operation.ReportDataRetrieved()?;
    tracing::info!(event = "activation.system_data_retrieved", intent_id = %intent.id, count,
        elapsed_ms = started.elapsed().as_millis());
    let scope = Scope::current()?;
    let executable = share_owner_executable(&std::env::current_exe()?)?;
    crate::delivery::deliver(
        &scope,
        &Activation::ShareSelection(intent.clone()),
        None,
        crate::OwnerLaunch::new(&executable),
    )?;
    operation.ReportCompleted()?;
    tracing::info!(event = "activation.system_share_completed", intent_id = %intent.id,
        elapsed_ms = started.elapsed().as_millis());
    Ok(())
}

pub(super) fn wait<T: RuntimeType + 'static>(
    operation: &IAsyncOperation<T>,
    deadline: Instant,
) -> anyhow::Result<T> {
    while operation.Status()? == AsyncStatus::Started {
        if Instant::now() >= deadline {
            let _ = operation.Cancel();
            anyhow::bail!(
                "The source application did not provide its files in time. {SAVE_LOCALLY}"
            );
        }
        std::thread::sleep(ACQUISITION_POLL);
    }
    Ok(operation.GetResults()?)
}

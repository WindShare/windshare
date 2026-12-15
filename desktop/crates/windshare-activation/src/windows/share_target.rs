use super::{
    Scope,
    installation::share_owner_executable,
    provenance::{AcquisitionContext, Provenance},
};
use crate::{Activation, EntrySource, IntentId, ShareIntent};
use std::{
    error::Error,
    fmt,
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

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum AcquisitionError {
    SaveLocally,
    CloudPlaceholder,
    SourceTimeout,
}

impl fmt::Display for AcquisitionError {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        const SAVE_LOCALLY: &str = "Save these items to a regular local folder first, then share them again. You can also select files directly in Explorer.";
        const CLOUD_PLACEHOLDER: &str = "This item isn’t fully downloaded on this device. Make it available on this device, then share it again.";

        match self {
            Self::SaveLocally => formatter.write_str(SAVE_LOCALLY),
            Self::CloudPlaceholder => formatter.write_str(CLOUD_PLACEHOLDER),
            Self::SourceTimeout => write!(
                formatter,
                "The source application did not provide its files in time. {SAVE_LOCALLY}"
            ),
        }
    }
}

impl Error for AcquisitionError {}

/// A share target owns the process through acquisition and handoff. Only a
/// non-share launch returns `None` to continue normal startup.
///
/// # Errors
/// Returns failures that still need a local reporter. When Windows accepts
/// the error, the process must exit unsuccessfully without a second dialog.
pub fn handle_activation(
    localize: impl FnOnce(&(dyn Error + 'static)) -> Option<String> + Send + 'static,
) -> anyhow::Result<Option<ExitCode>> {
    std::thread::Builder::new()
        .name("windshare-share-target".into())
        .spawn(move || handle_on_mta(localize))?
        .join()
        .map_err(|_| anyhow::anyhow!("Windows share acquisition failed"))?
}

fn handle_on_mta(
    localize: impl FnOnce(&(dyn Error + 'static)) -> Option<String>,
) -> anyhow::Result<Option<ExitCode>> {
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
    finish_share(intent_id, result, localize, |message| {
        operation.ReportError(&message.into())
    })
    .map(Some)
}

fn finish_share(
    intent_id: IntentId,
    result: anyhow::Result<()>,
    localize: impl FnOnce(&(dyn Error + 'static)) -> Option<String>,
    report_error: impl FnOnce(&str) -> windows::core::Result<()>,
) -> anyhow::Result<ExitCode> {
    let Err(error) = result else {
        return Ok(ExitCode::SUCCESS);
    };
    // Windows and the fallback dialog must offer the same recovery action.
    // Leave unknown platform errors intact, including their diagnostic context.
    let localized = localize(error.as_ref());
    let report = match &localized {
        Some(message) => report_error(message),
        None => report_error(&format!("{error:#}")),
    };
    tracing::error!(event = "activation.system_share_failed", %intent_id, %error,
        os_error = error.downcast_ref::<std::io::Error>().and_then(std::io::Error::raw_os_error),
        reported = report.is_ok(), report_error = ?report.as_ref().err());
    report
        .map(|()| ExitCode::FAILURE)
        .map_err(|_| match localized {
            Some(message) => error.context(message),
            None => error,
        })
}

fn acquire_and_handoff(operation: &ShareOperation, intent_id: IntentId) -> anyhow::Result<()> {
    let started = Instant::now();
    let deadline = started + ACQUISITION_TIMEOUT;
    let data = operation.Data()?;
    anyhow::ensure!(
        data.Contains(&StandardDataFormats::StorageItems()?)?,
        AcquisitionError::SaveLocally
    );
    let items = wait(&data.GetStorageItemsAsync()?, deadline)?;
    let count = items.Size()?;
    let item_count = count as usize;
    ShareIntent::validate_root_count(item_count)?;
    let provenance = Provenance::new();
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
            anyhow::bail!(AcquisitionError::SourceTimeout);
        }
        std::thread::sleep(ACQUISITION_POLL);
    }
    Ok(operation.GetResults()?)
}

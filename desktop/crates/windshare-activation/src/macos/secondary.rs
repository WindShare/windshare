use super::SelectionUrlError;
use crate::{Activation, MissingReceipt, ShareIntent};

#[cfg(target_os = "macos")]
mod appkit;

#[cfg(test)]
#[path = "secondary_tests.rs"]
mod tests;

type Selection = Result<ShareIntent, SelectionUrlError>;

/// Resolves the implicit window request of a secondary macOS bundle launch.
///
/// # Errors
/// Returns startup, selection or delivery failures to the pre-window error presenter.
#[cfg(target_os = "macos")]
pub fn forward_bundle_launch(
    scope: &super::Scope,
    launch: crate::OwnerLaunch<'_>,
) -> anyhow::Result<()> {
    forward(appkit::launch_selections()?, |activation| {
        crate::deliver(scope, activation, None, launch)
    })
}

fn forward(
    selections: Vec<Selection>,
    mut deliver: impl FnMut(&Activation) -> anyhow::Result<()>,
) -> anyhow::Result<()> {
    let session = std::process::id();
    tracing::info!(
        event = "activation.macos_secondary_launch",
        session,
        selections = selections.len(),
    );
    if selections.is_empty() {
        return deliver(&Activation::ShowWindow);
    }
    // A rejected selection is still an explicit request. Only an absence of
    // document events means "show window". Preserve separate requests and
    // report the first failure unless another share could be duplicated.
    let mut result = Ok(());
    for selection in selections {
        let delivery = match selection {
            Ok(intent) => {
                let id = intent.id;
                let count = intent.roots.len();
                deliver(&Activation::ShareSelection(intent)).inspect_err(|error| {
                    tracing::warn!(
                        event = "activation.macos_secondary_delivery_failed",
                        session,
                        intent_id = %id,
                        count,
                        %error,
                    );
                })
            }
            Err(error) => {
                tracing::warn!(
                    event = "activation.macos_secondary_selection_rejected",
                    session,
                    reason = error.reason(),
                );
                Err(error.into())
            }
        };
        if let Err(error) = delivery
            && (result.is_ok() || matches!(error.downcast_ref(), Some(MissingReceipt::Share)))
        {
            result = Err(error);
        }
    }
    result
}

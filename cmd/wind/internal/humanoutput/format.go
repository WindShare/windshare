package humanoutput

import (
	"strconv"
	"strings"
	"time"

	"github.com/windshare/windshare/cmd/wind/internal/command"
	"github.com/windshare/windshare/cmd/wind/internal/terminalcanvas"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/relayconfig"
)

const (
	binaryKilo = uint64(1) << 10
	binaryMega = uint64(1) << 20
	binaryGiga = uint64(1) << 30
	binaryTera = uint64(1) << 40
)

type byteDecimals uint8

const (
	oneDecimal  byteDecimals = 1
	twoDecimals byteDecimals = 2
)

func (d byteDecimals) scale() uint64 {
	if d == twoDecimals {
		return 100
	}
	return 10
}

type byteUnit struct {
	divisor  uint64
	suffix   string
	decimals byteDecimals
}

var promotingByteUnits = [...]byteUnit{
	{divisor: binaryKilo, suffix: "KB", decimals: oneDecimal},
	{divisor: binaryMega, suffix: "MB", decimals: oneDecimal},
	{divisor: binaryGiga, suffix: "GB", decimals: twoDecimals},
}

var largestByteUnit = byteUnit{divisor: binaryTera, suffix: "TB", decimals: twoDecimals}

func roundByteUnit(value uint64, unit byteUnit) (whole, frac uint64) {
	scale := unit.decimals.scale()
	whole = value / unit.divisor
	// Remainder is strictly below 2^40, so rem*100 + divisor/2 never overflows uint64.
	frac = ((value%unit.divisor)*scale + unit.divisor/2) / unit.divisor
	if frac == scale {
		whole++
		frac = 0
	}
	return whole, frac
}

func floorByteUnit(value uint64, unit byteUnit) (whole, frac uint64) {
	scale := unit.decimals.scale()
	whole = value / unit.divisor
	// Remainder is strictly below 2^40, so rem*100 never overflows uint64.
	frac = ((value % unit.divisor) * scale) / unit.divisor
	return whole, frac
}

func selectFloorByteUnit(value uint64) (whole, frac uint64, unit byteUnit) {
	for _, candidate := range promotingByteUnits {
		// Truncation never rounds up to 1024 in the current unit, so raw value
		// thresholds select the target unit directly.
		if value < candidate.divisor*binaryKilo {
			whole, frac = floorByteUnit(value, candidate)
			return whole, frac, candidate
		}
	}
	whole, frac = floorByteUnit(value, largestByteUnit)
	return whole, frac, largestByteUnit
}

func formatByteFraction(frac uint64, decimals byteDecimals) string {
	fracText := strconv.FormatUint(frac, 10)
	if decimals == twoDecimals && frac < 10 {
		return "0" + fracText
	}
	return fracText
}

func formatByteUnit(whole, frac uint64, unit byteUnit) string {
	return strconv.FormatUint(whole, 10) + "." + formatByteFraction(frac, unit.decimals) + " " + unit.suffix
}

func formatCompactByteUnit(whole, frac uint64, unit byteUnit) string {
	fracText := strings.TrimRight(formatByteFraction(frac, unit.decimals), "0")
	if fracText == "" {
		return strconv.FormatUint(whole, 10) + " " + unit.suffix
	}
	return strconv.FormatUint(whole, 10) + "." + fracText + " " + unit.suffix
}

// FormatBytes formats consumer-facing byte sizes on a binary 1024 base using
// intuitive B/KB/MB/GB/TB labels (matching desktop, web, Windows Explorer, and
// binary daily allowances; operator consoles and low-level limit errors retain
// IEC KiB/MiB/GiB labels). Values whose rounded display reaches 1024 promote to
// the next unit without converting large counters through float64.
func FormatBytes(value uint64) string {
	if value < binaryKilo {
		return strconv.FormatUint(value, 10) + " B"
	}
	for _, unit := range promotingByteUnits {
		whole, frac := roundByteUnit(value, unit)
		// Rounding can reach the next unit's threshold (1023.95 KB); showing
		// "1024.0 KB" would contradict the "1.0 MB" that 1,048,576 B reports.
		if whole < binaryKilo {
			return formatByteUnit(whole, frac, unit)
		}
	}
	whole, frac := roundByteUnit(value, largestByteUnit)
	return formatByteUnit(whole, frac, largestByteUnit)
}

// formatBytesFloor truncates downward to fixed decimals so lower-bound (>=) and
// unfinished progress displays never overstate confirmed bytes.
func formatBytesFloor(value uint64) string {
	if value < binaryKilo {
		return strconv.FormatUint(value, 10) + " B"
	}
	whole, frac, unit := selectFloorByteUnit(value)
	return formatByteUnit(whole, frac, unit)
}

// FormatBytesCompactFloor truncates downward and trims insignificant trailing
// fractional zeros for static balances so full binary quotas read cleanly
// (e.g. "10 GB") while any consumption conservatively drops below full ("9.99 GB").
func FormatBytesCompactFloor(value uint64) string {
	if value < binaryKilo {
		return strconv.FormatUint(value, 10) + " B"
	}
	whole, frac, unit := selectFloorByteUnit(value)
	return formatCompactByteUnit(whole, frac, unit)
}

// formatByteProgress formats a "current/total" progress ratio. Unfinished
// numerators truncate downward so exact-unit totals do not prematurely report
// full, while completed ratios use FormatBytes on both sides to prevent a
// boundary mismatch such as "1023.9 KB/1.0 MB".
func formatByteProgress(current, total uint64) string {
	if current < total {
		return formatBytesFloor(current) + "/" + FormatBytes(total)
	}
	return FormatBytes(current) + "/" + FormatBytes(total)
}

func FormatRate(bytesPerSecond uint64) string {
	return FormatBytes(bytesPerSecond) + "/s"
}

// secondTenthsPerMinute counts the 0.1s ticks FormatElapsed prints below one minute.
const secondTenthsPerMinute = 600

func FormatElapsed(elapsed time.Duration) string {
	if elapsed < 0 {
		elapsed = 0
	}
	if elapsed < time.Minute {
		tenths := (elapsed + 50*time.Millisecond) / (100 * time.Millisecond)
		// A value that rounds up to 60.0s belongs to the minute format below, which
		// prints it as "1m 0s"; "60.0s" would be a spelling no other duration uses.
		if tenths < secondTenthsPerMinute {
			return strconv.FormatInt(int64(tenths/10), 10) + "." + strconv.FormatInt(int64(tenths%10), 10) + "s"
		}
	}
	// Rounding after division keeps saturated durations (time.Sub clamps to the
	// maximum Duration) from wrapping into a negative sum.
	totalSeconds := uint64(elapsed / time.Second)
	if elapsed%time.Second >= time.Second/2 {
		totalSeconds++
	}
	return formatClockDuration(totalSeconds)
}

func FormatETA(seconds uint64) string {
	return formatClockDuration(seconds) + " left"
}

func formatClockDuration(totalSeconds uint64) string {
	if totalSeconds < 60 {
		return strconv.FormatUint(totalSeconds, 10) + "s"
	}
	if totalSeconds < 60*60 {
		return strconv.FormatUint(totalSeconds/60, 10) + "m " +
			strconv.FormatUint(totalSeconds%60, 10) + "s"
	}
	return strconv.FormatUint(totalSeconds/(60*60), 10) + "h " +
		strconv.FormatUint((totalSeconds/60)%60, 10) + "m"
}

func formatCount(value uint64) string {
	digits := strconv.FormatUint(value, 10)
	if len(digits) <= 3 {
		return digits
	}
	first := len(digits) % 3
	if first == 0 {
		first = 3
	}
	var output strings.Builder
	output.Grow(len(digits) + len(digits)/3)
	output.WriteString(digits[:first])
	for index := first; index < len(digits); index += 3 {
		output.WriteByte(',')
		output.WriteString(digits[index : index+3])
	}
	return output.String()
}

func escapedDisplay(text string) string {
	// Escaping here, before layout and styling, makes width decisions exact.
	// Canvas repeats the operation defensively, and visible escapes are idempotent.
	return terminalcanvas.EscapeText(text)
}

func escapedCatalogName(text string) string {
	return terminalcanvas.EscapeTextFunc(text, catalog.IsRejectedControlOrFormat)
}

func statusLine(symbol, text string, style terminalcanvas.Style) terminalcanvas.Line {
	if symbol == "" {
		return terminalcanvas.NewLine(
			terminalcanvas.Span{Text: text},
		)
	}
	return terminalcanvas.NewLine(
		terminalcanvas.Span{Text: symbol + " ", Style: style},
		terminalcanvas.Span{Text: text},
	)
}

const ConfigureRelaysGuidance = "add a relay with " + command.Name + " relay add <url>, or pass --relay for this share"

// Sub-second RetryAfter values (such as relay-core's 250ms lifecycle and
// admission polling hints) pace automatic client retries rather than human
// action; rounding them up to "Retry after 1s." distorts the delay and misleads
// CLI users after a terminal wait has already elapsed.
const minHumanRetryAfter = time.Second

// FailureReason describes what failed without appending manual retry advice.
// Non-terminal recovery attempts, interactive pause prompts, and live warnings
// use it because the command is still retrying or asking the user how to act.
func FailureReason(failure engine.Failure) string {
	return failureReason(failure)
}

const runtimeTeardownCleanupMessage = "Could not finish closing transfer resources cleanly."

// CleanupFailureReason describes a teardown or cleanup failure in the context
// of its cleanup scope so runtime handle/socket teardown never blames on-disk
// destination writes and output cleanup errors describe temporary-file cleanup
// instead of active download writes.
func CleanupFailureReason(failure engine.Failure, scope engine.ReceiveCleanupScope) string {
	return cleanupFailureReason(failure, scope)
}

func cleanupFailureReason(failure engine.Failure, scope engine.ReceiveCleanupScope) string {
	switch scope {
	case engine.ReceiveCleanupRuntime:
		return runtimeTeardownCleanupMessage
	case engine.ReceiveCleanupOutput:
		return outputCleanupFailureReason(failure)
	default:
		return failureReason(failure)
	}
}

func outputCleanupFailureReason(failure engine.Failure) string {
	switch failure.Code {
	case engine.FailureDeadline:
		return "Cleaning up temporary files timed out."
	case engine.FailureCanceled:
		return "Cleaning up temporary files was interrupted."
	case engine.FailureOutputBusy:
		return "Some temporary files are still in use. Close any program holding them open before cleaning up."
	case engine.FailureOutputOperationAlreadyRunning:
		return "Another WindShare command is still using this destination's temporary files."
	case engine.FailureOutputNeedsAttention:
		return "Temporary download data could not be cleaned up safely."
	case engine.FailureOwnedObjectUnknown:
		return "Files in the destination changed unexpectedly, so temporary data could not be removed safely."
	case engine.FailureCheckpointFailed, engine.FailureCheckpointInvalid, engine.FailureCheckpointRevisionConflict:
		return "Temporary checkpoint data could not be cleaned up safely."
	case engine.FailureOutputNoSpace:
		return "Not enough disk space in the destination while finishing cleanup."
	case engine.FailureOutputFailed:
		return "Could not clean up temporary files in the destination. Check folder permissions."
	case engine.FailureDestinationBinding:
		return destinationBindingCause(failure, true)
	case engine.FailureUnexpected:
		return "An unexpected error occurred while cleaning up temporary files."
	default:
		return failureReason(failure)
	}
}

func failureReason(failure engine.Failure) string {
	return appendFailureSourcePath(failureCause(failure), failure)
}

// failureMessage describes a terminal failure together with actionable user
// recovery advice and any human-scale RetryAfter cooldown.
func failureMessage(failure engine.Failure) string {
	if failure.Code == engine.FailureDestinationBinding {
		return destinationBindingMessage(failure, false)
	}
	message := failureCause(failure)
	if advice := failureRecoveryAdvice(failure.Code); advice != "" {
		message += " " + advice
	}
	if retry := formatHumanRetryAfter(failure.RetryAfter); retry != "" {
		message += " " + retry
	}
	return appendFailureSourcePath(message, failure)
}

func commandFailureMessage(command CommandKind, failure engine.Failure) string {
	if failure.Code == engine.FailureDestinationBinding {
		return destinationBindingMessage(failure, command == CommandResumeRetry)
	}
	message := failureMessage(failure)
	if command == CommandShare && (failure.Code == engine.FailureNetworkUnavailable || failure.Code == engine.FailureAccountStorageError) {
		message += " Alternatively, " + ConfigureRelaysGuidance + "."
	}
	return message
}

func failureCause(failure engine.Failure) string {
	switch failure.Code {
	case engine.FailureCanceled:
		return "The operation was interrupted."
	case engine.FailureDeadline:
		return "The operation timed out."
	case engine.FailureInvalidInput:
		return "The request is invalid."
	case engine.FailureNetworkUnavailable:
		return "The WindShare network is unavailable."
	case engine.FailureCapabilityInvalid:
		return "The share link or key is invalid."
	case engine.FailureSelectionMissing:
		return "The selected content was not found."
	case engine.FailureRetainedOutputMissing:
		return "No saved download matches this resume request."
	case engine.FailureSelectionCollision:
		message := "Selected names must differ even ignoring case. Rename one item or remove a duplicate selection."
		if failure.SelectionCollision != nil {
			return "Selected names collide: " + escapedDisplay(failure.SelectionCollision.FirstPath) + " and " +
				escapedDisplay(failure.SelectionCollision.SecondPath) + ". " + message
		}
		return message
	case engine.FailureRelayRouteNotFound:
		return relayconfig.RelayRouteGuidance(failure.RelayBaseHint)
	case engine.FailureRelayAccessDenied:
		return "Relay access was denied."
	case engine.FailureRelayAnonymousDisallowed:
		return "Anonymous shares are not available on these official relays."
	case engine.FailureAccountStorageError:
		return "The local account file cannot be read or is invalid."
	case engine.FailureRelayRejected:
		return "The relay rejected the request."
	case engine.FailureRelayUnavailable:
		return "The relay is unavailable."
	case engine.FailureRelayNotFound:
		return "The share is not currently available."
	case engine.FailureRelayStopped:
		return "A relay reported that its route for this share was stopped."
	case engine.FailureShareNotReady:
		return "The share is not ready yet."
	case engine.FailureShareStopped:
		return "This share has stopped. Ask the sender for a new link."
	case engine.FailureDirectUnavailable:
		return "The direct connection is unavailable."
	case engine.FailureDirectPolicy:
		return "The direct path was rejected by connection policy."
	case engine.FailureDirectBusy:
		return "A previous direct connection attempt is still finishing."
	case engine.FailureSourceUnavailable, engine.FailureSourceMissing, engine.FailureSourceAccessDenied,
		engine.FailureSourceUnsupported, engine.FailureSourceCloudPlaceholder,
		engine.FailureSourceOmitted, engine.FailureSourceChanged,
		engine.FailureSourceInvalidName, engine.FailureSourceFilesystemRoot:
		return sourceFailureMessage(failure)
	case engine.FailureCatalogUnavailable:
		return "The content catalog is unavailable."
	case engine.FailureSessionFailed:
		return "The transfer session failed."
	case engine.FailureDestinationBinding:
		return destinationBindingCause(failure, false)
	case engine.FailureOutputFailed, engine.FailureOutputNoSpace, engine.FailureOutputBusy, engine.FailureOutputOperationAlreadyRunning,
		engine.FailureCheckpointFailed,
		engine.FailureOutputNeedsAttention, engine.FailureDestinationCollision,
		engine.FailureCheckpointRevisionConflict, engine.FailureCheckpointInvalid, engine.FailureOwnedObjectUnknown:
		return outputFailureMessage(failure.Code)
	case engine.FailurePublication:
		return "The share link could not be published."
	default:
		return "An unexpected error occurred."
	}
}

func failureRecoveryAdvice(code engine.FailureCode) string {
	switch code {
	case engine.FailureNetworkUnavailable:
		return "Check your connection and retry."
	case engine.FailureRelayAccessDenied:
		return "Check your account or relay authorization."
	case engine.FailureRelayAnonymousDisallowed:
		return "Run wind account register or wind account login, then retry."
	case engine.FailureAccountStorageError:
		return "Repair or remove it, then retry."
	case engine.FailureRelayNotFound:
		return "Retry the original link."
	case engine.FailureOutputNoSpace:
		return "Free disk space and retry."
	default:
		return ""
	}
}

func formatHumanRetryAfter(retryAfter time.Duration) string {
	if retryAfter < minHumanRetryAfter {
		return ""
	}
	seconds := uint64(retryAfter / time.Second)
	if retryAfter%time.Second != 0 {
		seconds++
	}
	return "Retry after " + formatClockDuration(seconds) + "."
}

func appendFailureSourcePath(message string, failure engine.Failure) string {
	if failure.SourcePath == "" {
		return message
	}
	if failure.Code == engine.FailureSourceInvalidName {
		return message + " Path: " + escapedCatalogName(failure.SourcePath)
	}
	return message + " Path: " + escapedDisplay(failure.SourcePath)
}

func outputFailureMessage(code engine.FailureCode) string {
	switch code {
	case engine.FailureOutputNoSpace:
		return "The destination has no space left on the device."
	case engine.FailureOutputBusy:
		return "The destination is busy. Check for another WindShare command or a program holding its files open before retrying."
	case engine.FailureOutputOperationAlreadyRunning:
		return "This download is already running at this destination. Check the running command; if the download stops before completing, rerun this command to resume."
	case engine.FailureCheckpointFailed:
		return "The recovery checkpoint could not be updated safely."
	case engine.FailureOutputNeedsAttention:
		return "The destination needs attention before the transfer can continue."
	case engine.FailureDestinationCollision:
		return "Existing destinations prevented one or more files from completing."
	case engine.FailureCheckpointRevisionConflict:
		return "Local resume data belongs to another source revision; no destination was replaced."
	case engine.FailureCheckpointInvalid:
		return "Local resume data has an invalid checkpoint binding; existing evidence was preserved."
	case engine.FailureOwnedObjectUnknown:
		return "Local resume data disagrees about which destination object it owns; no automatic change was made."
	default:
		return "The destination could not be updated safely."
	}
}

func destinationBindingSubject(path string) string {
	if path == "" {
		return "The output directory"
	}
	return `Output directory "` + escapedDisplay(path) + `"`
}

func destinationBindingCause(failure engine.Failure, existingOnly bool) string {
	subject := destinationBindingSubject(failure.DestinationPath)
	switch failure.DestinationBinding {
	case engine.DestinationBindingAccessDenied:
		if existingOnly {
			return subject + " could not be opened or written: permission denied."
		}
		return subject + " could not be created, opened, or written: permission denied."
	case engine.DestinationBindingNotFound:
		if existingOnly {
			return subject + " was not found."
		}
		return subject + " could not be created or opened: path not found."
	case engine.DestinationBindingNotADirectory:
		return subject + " is not a directory."
	case engine.DestinationBindingReadOnly:
		return subject + " is on a read-only filesystem."
	case engine.DestinationBindingUnsupportedFilesystem:
		return subject + " is on a filesystem that does not support safe downloads (common on network shares)."
	case engine.DestinationBindingNoSpace:
		return subject + " has no space left on the device."
	case engine.DestinationBindingInUse:
		return subject + " is in use by another program."
	case engine.DestinationBindingIO:
		return subject + " could not be read or written (I/O error)."
	default:
		return subject + " could not be used."
	}
}

func destinationBindingAdvice(reason engine.DestinationBindingReason, existingOnly bool) string {
	switch reason {
	case engine.DestinationBindingAccessDenied:
		if existingOnly {
			return "Make it writable, or check -o."
		}
		return "Make it writable, or choose another directory with -o."
	case engine.DestinationBindingNotFound:
		return "Check -o."
	case engine.DestinationBindingNotADirectory:
		if existingOnly {
			return "Check -o."
		}
		return "Choose a directory with -o."
	case engine.DestinationBindingReadOnly:
		if existingOnly {
			return "Remount it writable, or check -o."
		}
		return "Choose a writable directory with -o."
	case engine.DestinationBindingUnsupportedFilesystem:
		if existingOnly {
			return "Check -o."
		}
		return "Choose a directory on a local disk with -o."
	case engine.DestinationBindingNoSpace:
		if existingOnly {
			return "Free disk space and retry."
		}
		return "Free disk space, or choose another directory with -o."
	case engine.DestinationBindingInUse:
		if existingOnly {
			return "Close the program using it and retry."
		}
		return "Close the program using it and retry, or choose another directory with -o."
	case engine.DestinationBindingIO:
		if existingOnly {
			return "Check the disk and retry."
		}
		return "Check the disk, or choose another directory with -o."
	default:
		if existingOnly {
			return "Check that -o names an existing writable directory."
		}
		return "Check that -o names a writable directory or a path where one can be created."
	}
}

func destinationBindingMessage(failure engine.Failure, existingOnly bool) string {
	return destinationBindingCause(failure, existingOnly) + " " +
		destinationBindingAdvice(failure.DestinationBinding, existingOnly)
}

func sourceFailureMessage(failure engine.Failure) string {
	switch failure.Code {
	case engine.FailureSourceMissing:
		return "Source path not found. Check the path and try again."
	case engine.FailureSourceAccessDenied:
		return "Permission denied while opening the source. Check read access to the source and its parent directory."
	case engine.FailureSourceUnsupported:
		return "This source cannot be shared safely. Select a regular file or directory on a supported filesystem."
	case engine.FailureSourceCloudPlaceholder:
		return "This item is stored in the cloud and not fully available on this device. Make this item available on this device, then share it again."
	case engine.FailureSourceInvalidName:
		return sourceInvalidNameMessage(failure.SourceInvalidName)
	case engine.FailureSourceFilesystemRoot:
		return "A filesystem or drive root cannot be shared directly. Select a file or directory inside it."
	case engine.FailureSourceOmitted:
		return "The sender could not include some source items. Ask the sender to check the skipped names and reasons, fix the source, and share it again."
	case engine.FailureSourceChanged:
		if failure.SourcePath != "" {
			return "The source changed while it was being opened. Retry the share."
		}
		return "The source content changed during transfer."
	default:
		return "The source content is unavailable."
	}
}

func sourceInvalidNameMessage(detail engine.SourceInvalidName) string {
	switch detail.Reason {
	case engine.InvalidNameControlOrFormat:
		if codePoint := detail.CodePoint(); codePoint != "" {
			return "This item's name contains an unsupported control or format character (" + codePoint + "). Rename it, then share it again."
		}
		return "This item's name contains an unsupported control or format character. Rename it, then share it again."
	case engine.InvalidNamePathSeparator:
		return "This item's name contains a slash or backslash. Rename it, then share it again."
	case engine.InvalidNameInvalidUTF8:
		return "This item's name is not valid UTF-8. Rename it, then share it again."
	case engine.InvalidNameTooLong:
		return "This item's name is too long to share. Shorten its name, then share it again."
	case engine.InvalidNameEmptyOrRelative:
		return "This item does not have a shareable name. Select a named file or directory."
	default:
		return "This item's name cannot be used in a share. Rename it, then share it again."
	}
}

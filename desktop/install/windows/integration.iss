type
  TIntegrationOutcome = (ioNotAttempted, ioEnabled, ioDisabled, ioUnsupported, ioRestored, ioFailed, ioRecoveryFailed);

var
  IntegrationOutcome: TIntegrationOutcome;

function SaveIntegration: Boolean;
var
  Failure: String;
begin
  if RequestedMode = 'none' then
    Result := DeleteInstalledFile(IntegrationFile, Failure)
  else
    Result := not ReplacedFile(GetFileAttributesW(IntegrationFile)) and
      WriteSelector(Candidate, IntegrationFile);
  if not Result then
    Trace('integration_record_failed', 'generation=' + Candidate)
  else if RequestedMode = 'none' then
    IntegratedGeneration := ''
  else
    IntegratedGeneration := Candidate;
end;

procedure PublishIntegration;
var
  MessageText, Outcome, RecoveryStatus, Reason: String;
begin
  if ApplyIntegration(Candidate) and SaveIntegration then
  begin
    if RequestedMode <> 'none' then
    begin
      IntegrationOutcome := ioEnabled;
      Outcome := 'enabled';
    end
    else if CanOfferContextMenu then
    begin
      IntegrationOutcome := ioDisabled;
      Outcome := 'disabled';
    end
    else
    begin
      IntegrationOutcome := ioUnsupported;
      Outcome := 'unsupported';
    end;
  end
  else
  begin
    if RequestedMode = 'none' then
    begin
      Reason := 'removal_failed';
      MessageText := CustomMessage('RemovalWarning');
    end
    else
    begin
      Reason := 'registration_failed';
      MessageText := CustomMessage('RegistrationWarning');
    end;
    // A successful removal of a partial registration leaves nothing to pin.
    // If compensation also fails, either generation may still serve Explorer.
    if not ApplyIntegration(IntegratedGeneration) then
    begin
      IntegrationOutcome := ioRecoveryFailed;
      RecoveryStatus := 'recovery_failed';
      Outcome := 'recovery_failed';
    end
    else if IntegratedGeneration = '' then
    begin
      IntegrationOutcome := ioFailed;
      RecoveryStatus := 'removed';
      Outcome := 'failed';
    end
    else
    begin
      IntegrationOutcome := ioRestored;
      RecoveryStatus := 'restored';
      Outcome := 'restored';
      MessageText := CustomMessage('RestoredWarning');
    end;
    ReportProblem('integration_warning', 'integration', Reason, RecoveryStatus);
    SuppressibleMsgBox(MessageText, mbInformation, MB_OK, IDOK);
  end;
  Trace('integration_result', 'generation=' + Candidate + ' outcome=' + Outcome +
    ' integrated=' + IntegratedGeneration);
end;

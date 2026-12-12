type
  TIntegrationOutcome = (ioNotAttempted, ioEnabled, ioDisabled, ioUnsupported, ioRestored, ioFailed, ioRecoveryFailed);

var
  IntegrationOutcome: TIntegrationOutcome;

procedure RecordIntegration;
begin
  // Inno recreates the uninstall key even when the previous provider survives.
  if not RegWriteStringValue(HKCU, UninstallKey, IntegrationValue, IntegratedGeneration) then
    Trace('integration_record_failed', 'generation=' + IntegratedGeneration);
end;

procedure PublishIntegration;
var
  MessageText, Outcome, Reason: String;
begin
  // Activation is already durable. An Explorer failure cannot revoke a usable
  // installation, and a restored command may still load its previous DLL.
  if ApplyIntegration(Candidate) then
  begin
    if RequestedMode <> 'none' then
    begin
      IntegrationOutcome := ioEnabled;
      IntegratedGeneration := Candidate;
      Outcome := 'enabled';
    end
    else
    begin
      IntegratedGeneration := '';
      if CanOfferContextMenu then
      begin
        IntegrationOutcome := ioDisabled;
        Outcome := 'disabled';
      end
      else
      begin
        IntegrationOutcome := ioUnsupported;
        Outcome := 'unsupported';
      end;
    end;
  end
  else
  begin
    IntegrationOutcome := ioFailed;
    Outcome := 'failed';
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
    if ApplyIntegration(IntegratedGeneration) then
    begin
      if IntegratedGeneration <> '' then
      begin
        IntegrationOutcome := ioRestored;
        Outcome := 'restored';
        MessageText := CustomMessage('RestoredWarning');
      end;
    end
    else
    begin
      IntegrationOutcome := ioRecoveryFailed;
      Outcome := 'recovery_failed';
    end;
  end;
  RecordIntegration;
  if MessageText <> '' then
  begin
    ReportProblem('integration_warning', 'integration', Reason, Outcome);
    SuppressibleMsgBox(MessageText, mbInformation, MB_OK, IDOK);
  end;
  Trace('integration_result', 'generation=' + Candidate + ' outcome=' + Outcome +
    ' integrated=' + IntegratedGeneration);
end;

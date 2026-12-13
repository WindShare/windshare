type
  TProviderSource = (psAbsent, psReceipt, psRegistry, psUnknown);
  TExplorerProvider = record
    Source: TProviderSource;
    Generation: String;
  end;
  TIntegrationOutcome = (ioNotAttempted, ioEnabled, ioDisabled, ioUnsupported, ioRestored, ioFailed, ioRecoveryFailed);

var
  Provider: TExplorerProvider;
  IntegrationOutcome: TIntegrationOutcome;

function ReceiptApplies(const Recorded, Live: String): Boolean;
begin
  // A crash can leave COM half-written. Otherwise the live command takes
  // precedence over stale receipts, especially after a failed opt-out.
  if (Interruption = ipAfterSwitch) and (GenerationMode(Previous) <> 'none') then
    Result := True
  else if GenerationMode(Recorded) = 'classic' then
    Result := Recorded = Live
  else
    Result := (Live = '') and HasInstalledSparsePackage(IdentityName);
end;

function RegistrationKeyMissing(const Key: String): Boolean;
var
  Handle, Code: DWORD;
begin
  // Access denied is not permission to remove an unknown registration.
  Code := RegOpenKeyExW(HKEY_CURRENT_USER, Key, 0, KEY_QUERY_VALUE_64, Handle);
  if Code = 0 then
    RegCloseKey(Handle);
  Result := MissingPath(Code);
end;

function InspectProvider(var Generation: String): TProviderSource;
var
  Recorded, Live: String;
begin
  Generation := '';
  Result := psUnknown;
  if Publication = pubSelected then
  begin
    Live := RegisteredClassicGeneration;
    if ReadGeneration(IntegrationFile, Recorded) and (GenerationMode(Recorded) <> 'none') and
      (PayloadKind(Payload(Recorded)) <> '') and HasShellLibrary(Payload(Recorded)) and
      ReceiptApplies(Recorded, Live) then
    begin
      Generation := Recorded;
      Result := psReceipt;
      Exit;
    end;
    if Live <> '' then
    begin
      Generation := Live;
      Result := psRegistry;
      Exit;
    end;
  end;
  if RegistrationKeyMissing(VerbPath) and RegistrationKeyMissing(ClassPath) and
    not HasInstalledSparsePackage(IdentityName) then
    Result := psAbsent;
end;

procedure InspectIntegration;
var
  Source: String;
begin
  Provider.Source := InspectProvider(Provider.Generation);
  case Provider.Source of
    psAbsent: Source := 'absent';
    psReceipt: Source := 'receipt';
    psRegistry: Source := 'registry';
    psUnknown: Source := 'unverified';
  end;
  Trace('integration_inspected', 'source=' + Source + ' generation=' + Provider.Generation);
end;

function SaveProvider(const Name: String; var Failure: TFailureDetail): Boolean;
var
  Temp: String;
begin
  Result := False;
  if ReplacedFile(GetFileAttributesW(IntegrationFile)) then
    Failure := FailureAt('check_integration_record')
  else if StageSelector(Name, Temp, Failure) then
    Result := ReplaceSelector(Temp, IntegrationFile, Failure);
  if Result then
  begin
    Provider.Source := psReceipt;
    Provider.Generation := Name;
  end
  else
    Trace('integration_record_failed', 'generation=' + Name + FailureFields(Failure, ''));
end;

function RecoverInterruptedIntegration(var Failure: TFailureDetail): Boolean;
begin
  // An unavailable task or a completed opt-out must never reinstall a stale
  // provider. A live Classic registration needs no replay to be usable.
  Result := True;
  if (GenerationMode(Previous) = 'none') or (IntegrationAction = iaUnavailable) then
    Exit;
  case Provider.Source of
    psReceipt: Result := RegisterIntegration(Provider.Generation, Failure);
    psUnknown:
      begin
        Failure := FailureAt('verify_provider');
        Result := False;
      end;
  end;
end;

function EnsurePreviousProvider(var Failure: TFailureDetail): Boolean;
begin
  // A denied registry write can leave the previous command intact. Avoid
  // requiring write access to restore something that already works.
  if (GenerationMode(Provider.Generation) = 'classic') and
    (RegisteredClassicGeneration = Provider.Generation) then
    Result := RemoveSparse(Failure)
  else
    Result := RegisterIntegration(Provider.Generation, Failure);
end;

function RetainIntegration: TIntegrationOutcome;
var
  ReceiptFailure: TFailureDetail;
begin
  case Provider.Source of
    psAbsent: Result := ioFailed;
    psReceipt, psRegistry:
      begin
        // A later setup can rediscover a live Classic command even if
        // repairing its receipt fails.
        if Provider.Source = psRegistry then
          SaveProvider(Provider.Generation, ReceiptFailure);
        Result := ioRestored;
      end;
  else
    Result := ioRecoveryFailed;
  end;
end;

function RestoreIntegration(var Failure: TFailureDetail): TIntegrationOutcome;
begin
  Result := ioRecoveryFailed;
  case Provider.Source of
    psAbsent: if not RemoveIntegration(Failure) then Exit;
    psReceipt, psRegistry: if not EnsurePreviousProvider(Failure) then Exit;
  end;
  Result := RetainIntegration;
end;

function DisableIntegration(var Failure: TFailureDetail): TIntegrationOutcome;
var
  Code: DWORD;
begin
  // Never compensate a failed opt-out by adding back a removed command.
  Result := ioRecoveryFailed;
  if not RemoveIntegration(Failure) then
    Exit;
  Provider.Source := psAbsent;
  Provider.Generation := '';
  if TryDeleteInstalledFile(IntegrationFile, Code) then
    Result := ioDisabled
  else
  begin
    Failure := Win32Failure('remove_integration_record', Code);
    Trace('integration_record_failed', 'reason=' + DeletionFailure(Code));
  end;
end;

procedure PublishIntegration;
var
  Outcome, RecoveryStatus, Reason: String;
  Failure, RestoreFailure: TFailureDetail;
begin
  case IntegrationAction of
    iaUnavailable:
      begin
        // A native Classic command can still dispatch to the selected app
        // through windshare-active. Leave the working DLL and COM keys alone.
        if Provider.Source = psRegistry then
          SaveProvider(Provider.Generation, Failure);
        IntegrationOutcome := ioUnsupported;
      end;
    iaRemove:
      begin
        Reason := 'removal_failed';
        IntegrationOutcome := DisableIntegration(Failure);
      end;
    iaRegister:
      if not VerifyCandidateCommand(Failure) then
      begin
        // No registration was attempted. Replaying an old sparse package
        // could remove a working entry just because its replacement failed.
        Reason := 'verification_failed';
        if Provider.Source = psAbsent then
          RecoveryStatus := 'not_needed';
        if Recovery = rrShell then
        begin
          RestoreFailure := RecoveryFailure;
          IntegrationOutcome := ioRecoveryFailed;
        end
        else
          IntegrationOutcome := RetainIntegration;
      end
      else if RegisterIntegration(Candidate, Failure) and SaveProvider(Candidate, Failure) then
        IntegrationOutcome := ioEnabled
      else
      begin
        Reason := 'registration_failed';
        IntegrationOutcome := RestoreIntegration(RestoreFailure);
        if IntegrationOutcome = ioFailed then
          RecoveryStatus := 'removed';
      end;
  end;
  case IntegrationOutcome of
    ioEnabled: Outcome := 'enabled';
    ioDisabled: Outcome := 'disabled';
    ioUnsupported: Outcome := 'unsupported';
    ioRestored: Outcome := 'restored';
    ioFailed: Outcome := 'failed';
    ioRecoveryFailed: Outcome := 'recovery_failed';
  end;
  if IntegrationOutcome in [ioRestored, ioFailed, ioRecoveryFailed] then
  begin
    if Provider.Source = psUnknown then
      RecoveryStatus := 'unverified'
    else if RecoveryStatus = '' then
      RecoveryStatus := Outcome;
    ReportProblem('integration_warning', 'integration', Reason + FailureFields(Failure, ''),
      RecoveryStatus + FailureFields(RestoreFailure, 'recovery_'));
  end;
  // Even a retained command resolves its icon from the newly selected runtime.
  if (Provider.Generation <> '') and not FileExists(AddBackslash(Payload(Candidate)) + ShellIcon) then
    Trace('shell_icon_missing', 'generation=' + Candidate + ' provider=' + Provider.Generation);
  Trace('integration_result', 'generation=' + Candidate + ' outcome=' + Outcome +
    ' integrated=' + Provider.Generation);
end;

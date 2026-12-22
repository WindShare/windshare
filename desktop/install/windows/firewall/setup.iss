const
  FirewallTask = 'firewall';
  UacCancelled = 1223;

type
  TFirewallOutcome = (foSkipped, foApplied, foUnchanged, foPreserved, foDeclined, foPartial, foFailed, foUnknown);
  TFirewallResult = record
    Outcome: TFirewallOutcome;
    PreservedBlock: Boolean;
  end;

var
  FirewallSetup: TFirewallResult;

function FirewallWarning(Outcome: TFirewallOutcome): Boolean;
begin
  Result := Outcome in [foPartial, foFailed, foUnknown];
end;

function ExecuteFirewall(const Command: String; var Failure: TFailureDetail): Boolean;
begin
  try
    Result := RunChecked('firewall', ExpandConstant('{sys}\WindowsPowerShell\v1.0\powershell.exe'),
      '-NoLogo -NoProfile -NonInteractive -EncodedCommand ' + Command,
      ExtractFileDir(LauncherPath), Failure);
  except
    Failure := FailureAt('firewall');
    Result := False;
  end;
end;

function FirewallResultFromExit(Code: Integer): TFirewallResult;
begin
  Result.PreservedBlock := (Code and FirewallPreservedBlockFlag) <> 0;
  case Code and (not FirewallPreservedBlockFlag) of
    0: Result.Outcome := foApplied;
    FirewallUnchangedExit: Result.Outcome := foUnchanged;
    FirewallPreservedExit: Result.Outcome := foPreserved;
  else
    begin
      // Errors carry the full native code, with no policy observation.
      Result.PreservedBlock := False;
      case Code of
        UacCancelled: Result.Outcome := foDeclined;
        FirewallPartialExit: Result.Outcome := foPartial;
        FirewallUnknownExit: Result.Outcome := foUnknown;
      else
        Result.Outcome := foFailed;
      end;
    end;
  end;
end;

function RunFirewall(const Command, Intent, Recovery: String): TFirewallResult;
var
  Failure: TFailureDetail;
  Outcome, Fields: String;
begin
  Trace('firewall_requested', 'intent=' + Intent);
  if ExecuteFirewall(Command, Failure) then
    Result := FirewallResultFromExit(0)
  else if Failure.Source = csChildExit then
    Result := FirewallResultFromExit(Failure.Code)
  else
  begin
    Result.Outcome := foFailed;
    Result.PreservedBlock := False;
  end;
  case Result.Outcome of
    foApplied: Outcome := 'applied';
    foUnchanged: Outcome := 'unchanged';
    foPreserved: Outcome := 'preserved_external';
    foDeclined: Outcome := 'declined';
    foPartial: Outcome := 'partial';
    foUnknown: Outcome := 'unknown';
  else
    Outcome := 'failed';
  end;
  if FirewallWarning(Result.Outcome) then
    ReportProblem('firewall_warning', 'firewall', Intent + '_' + Outcome + FailureFields(Failure, ''), Recovery);
  Fields := 'intent=' + Intent + ' outcome=' + Outcome;
  if Result.PreservedBlock then
    Fields := Fields + ' preserved_block=1';
  Trace('firewall_result', Fields + FailureFields(Failure, ''));
end;

function ConfigureFirewall(Silent, Selected: Boolean): TFirewallResult;
begin
  Result.Outcome := foSkipped;
  Result.PreservedBlock := False;
  // Even an answer file from an interactive install must never trigger UAC
  // when replayed by unattended software distribution.
  if Silent then
    Trace('firewall_result', 'outcome=skipped reason=silent')
  else if not Selected then
    Trace('firewall_result', 'outcome=skipped reason=unselected')
  else
    Result := RunFirewall(FirewallAddCommand, 'add_missing', 'retry_setup');
end;

function HasOwnedFirewallRules: Boolean;
var
  Failure: TFailureDetail;
begin
  // A writer can finish after Setup stops waiting. A same-path reinstall
  // must find those rules even when the user skipped configuration.
  Result := ExecuteFirewall(FirewallInspectCommand, Failure);
  if Result then
    Trace('firewall_result', 'intent=inspect outcome=present')
  else if (Failure.Source = csChildExit) and (Failure.Code = FirewallAbsentExit) then
    Trace('firewall_result', 'intent=inspect outcome=absent')
  else
  begin
    Trace('firewall_result', 'intent=inspect outcome=unknown' + FailureFields(Failure, ''));
    ReportProblem('firewall_warning', 'firewall', 'inspect_unknown' + FailureFields(Failure, ''), 'remove_manually');
  end;
end;

function ConfirmFirewallRemoval: Boolean;
begin
  Result := SuppressibleMsgBox(CustomMessage('RemoveFirewallRules'), mbConfirmation,
    MB_YESNO or MB_DEFBUTTON1, IDNO) = IDYES;
end;

procedure OfferFirewallRemoval(Silent: Boolean);
var
  Removal: TFirewallResult;
begin
  if Silent then
  begin
    Trace('firewall_result', 'intent=remove outcome=skipped reason=silent');
    Exit;
  end;
  if not HasOwnedFirewallRules then
    Exit;
  if not ({#FirewallConfirmRemoval}) then
    Trace('firewall_result', 'intent=remove outcome=skipped reason=unselected')
  else
  begin
    Removal := RunFirewall(FirewallRemoveCommand, 'remove', 'remove_manually');
    if FirewallWarning(Removal.Outcome) then
      SuppressibleMsgBox(CustomMessage('FirewallRemovalWarning'), mbInformation, MB_OK, IDOK);
  end;
end;

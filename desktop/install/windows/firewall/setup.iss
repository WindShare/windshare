const
  FirewallTask = 'firewall';
  UacCancelled = 1223;

type
  TFirewallOutcome = (foSkipped, foApplied, foUnchanged, foPreserved, foDeclined, foPartial, foFailed, foUnknown);

var
  FirewallOutcome: TFirewallOutcome;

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

function RunFirewall(const Command, Intent, Recovery: String): TFirewallOutcome;
var
  Failure: TFailureDetail;
  Outcome: String;
begin
  Trace('firewall_requested', 'intent=' + Intent);
  Result := foFailed;
  Outcome := 'failed';
  if ExecuteFirewall(Command, Failure) then
  begin
    Result := foApplied;
    Outcome := 'applied';
  end
  else if Failure.Source = csChildExit then
    case Failure.Code of
      FirewallUnchangedExit: begin Result := foUnchanged; Outcome := 'unchanged'; end;
      FirewallPreservedExit: begin Result := foPreserved; Outcome := 'preserved_external'; end;
      UacCancelled: begin Result := foDeclined; Outcome := 'declined'; end;
      FirewallPartialExit: begin Result := foPartial; Outcome := 'partial'; end;
      FirewallUnknownExit: begin Result := foUnknown; Outcome := 'unknown'; end;
    end;
  if FirewallWarning(Result) then
    ReportProblem('firewall_warning', 'firewall', Intent + '_' + Outcome + FailureFields(Failure, ''), Recovery);
  Trace('firewall_result', 'intent=' + Intent + ' outcome=' + Outcome + FailureFields(Failure, ''));
end;

function ConfigureFirewall(Silent, Selected: Boolean): TFirewallOutcome;
begin
  Result := foSkipped;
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
  Outcome: TFirewallOutcome;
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
    Outcome := RunFirewall(FirewallRemoveCommand, 'remove', 'remove_manually');
    if FirewallWarning(Outcome) then
      SuppressibleMsgBox(CustomMessage('FirewallRemovalWarning'), mbInformation, MB_OK, IDOK);
  end;
end;

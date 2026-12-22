const
  FirewallTask = 'firewall';
  UacCancelled = 1223;
  // Inno replaces its uninstall key on upgrade. The receipt only decides
  // whether to offer removal. The writer verifies ownership independently.
  FirewallKey = 'Software\' + IdentityName + '.Firewall';
  FirewallLauncher = 'Launcher';

type
  TFirewallOutcome = (foSkipped, foApplied, foUnchanged, foPreserved, foDeclined, foPartial, foFailed);

var
  FirewallOutcome: TFirewallOutcome;

function RunFirewall(const Command, Intent, Recovery: String): TFirewallOutcome;
var
  Failure: TFailureDetail;
  Outcome: String;
begin
  Trace('firewall_requested', 'intent=' + Intent);
  Result := foFailed;
  Outcome := 'failed';
  try
    if RunChecked('firewall', ExpandConstant('{sys}\WindowsPowerShell\v1.0\powershell.exe'),
      '-NoLogo -NoProfile -NonInteractive -EncodedCommand ' + Command,
      ExtractFileDir(LauncherPath), Failure) then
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
      end;
  except
    Failure := FailureAt('firewall');
  end;
  if Result in [foPartial, foFailed] then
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
  begin
    Result := RunFirewall(FirewallAddCommand, 'add_missing', 'retry_setup');
    // Existing third-party policy alone gives this install nothing to remove.
    if Result in [foApplied, foUnchanged, foPartial] then
      if not RegWriteStringValue(HKCU, FirewallKey, FirewallLauncher, LauncherPath) then
        Trace('firewall_receipt_failed', 'recovery=remove_manually');
  end;
end;

function ConfirmFirewallRemoval: Boolean;
begin
  Result := SuppressibleMsgBox(CustomMessage('RemoveFirewallRules'), mbConfirmation,
    MB_YESNO or MB_DEFBUTTON2, IDNO) = IDYES;
end;

procedure OfferFirewallRemoval(Silent: Boolean);
var
  Recorded: String;
  Outcome: TFirewallOutcome;
begin
  if not RegQueryStringValue(HKCU, FirewallKey, FirewallLauncher, Recorded) then
    Exit;
  // Never use the receipt itself as a command target, even after relocation.
  if Silent then
    Trace('firewall_result', 'intent=remove outcome=skipped reason=silent')
  else if CompareText(Recorded, LauncherPath) <> 0 then
    Trace('firewall_result', 'intent=remove outcome=skipped reason=path_changed')
  else if not ({#FirewallConfirmRemoval}) then
    Trace('firewall_result', 'intent=remove outcome=skipped reason=unselected')
  else
  begin
    Outcome := RunFirewall(FirewallRemoveCommand, 'remove', 'remove_manually');
    if Outcome in [foPartial, foFailed] then
      SuppressibleMsgBox(CustomMessage('FirewallRemovalWarning'), mbInformation, MB_OK, IDOK);
  end;
  RegDeleteValue(HKCU, FirewallKey, FirewallLauncher);
  RegDeleteKeyIfEmpty(HKCU, FirewallKey);
end;

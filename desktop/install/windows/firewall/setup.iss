const
  FirewallTask = 'firewall';
  UacCancelled = 1223;

type
  TFirewallOutcome = (foSkipped, foApplied, foDeclined, foFailed);

var
  FirewallOutcome: TFirewallOutcome;

function ConfigureFirewall(Silent, Selected: Boolean): TFirewallOutcome;
var
  Failure: TFailureDetail;
begin
  Result := foSkipped;
  // Even an answer file from an interactive install must never trigger UAC
  // when replayed by unattended software distribution.
  if Silent then
  begin
    Trace('firewall_result', 'outcome=skipped reason=silent');
    Exit;
  end;
  if not Selected then
  begin
    Trace('firewall_result', 'outcome=skipped reason=unselected');
    Exit;
  end;
  Trace('firewall_requested', 'generation=' + Candidate);
  try
    if RunChecked('firewall', ExpandConstant('{sys}\WindowsPowerShell\v1.0\powershell.exe'),
      '-NoLogo -NoProfile -NonInteractive -EncodedCommand ' + FirewallCommand,
      ExtractFileDir(LauncherPath), Failure) then
    begin
      Result := foApplied;
      Trace('firewall_result', 'outcome=applied');
      Exit;
    end;
  except
    Failure := FailureAt('firewall');
  end;
  if (Failure.Source = csChildExit) and (Failure.Code = UacCancelled) then
  begin
    Result := foDeclined;
    Trace('firewall_result', 'outcome=declined' + FailureFields(Failure, ''));
    Exit;
  end;
  Result := foFailed;
  ReportProblem('firewall_warning', 'firewall', 'configuration_failed' + FailureFields(Failure, ''), 'retry_setup');
  Trace('firewall_result', 'outcome=failed' + FailureFields(Failure, ''));
end;

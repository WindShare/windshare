var
  TaskDefaultsApplied: Boolean;

function TaskSpecified(const TaskName: String): Boolean;
var
  Merged, Inf: String;
begin
  // A full task list also expresses an opt-out by omission. Let Inno apply
  // explicit choices, including unattended installs and saved answer files.
  Inf := ExpandConstant('{param:LOADINF|}');
  Merged := ',' + Lowercase(ExpandConstant('{param:MERGETASKS|}')) + ',';
  StringChangeEx(Merged, ' ', '', True);
  Result := (ExpandConstant('{param:TASKS|$}') <> '$') or
    ((Inf <> '') and IniKeyExists('Setup', 'Tasks', ExpandFileName(Inf))) or
    (Pos(',' + TaskName + ',', Merged) > 0) or
    (Pos(',!' + TaskName + ',', Merged) > 0) or
    (Pos(',*' + TaskName + ',', Merged) > 0);
end;

function NextButtonClick(CurPageID: Integer): Boolean;
var
  Problem: String;
begin
  Result := True;
  // Interactive users can correct a conflict in place. PrepareToInstall checks all
  // entry points again, including /DIR, /LOADINF and unattended installs.
  if WizardSilent or ((CurPageID <> wpSelectDir) and (CurPageID <> wpSelectTasks)) then
    Exit;
  Problem := DestinationError(WizardDirValue, InspectDirectory);
  if Problem <> '' then
  begin
    MsgBox(Problem, mbError, MB_OK);
    Result := False;
  end;
end;

procedure ShowInstallOptions;
var
  Delta: Integer;
begin
  // Returning from the location picker must preserve both choices. Inno can
  // restore a previous task even when it is unchecked in a fresh installer.
  if not TaskDefaultsApplied then
  begin
    TaskDefaultsApplied := True;
    InitializeDesktopTask(TaskSpecified(DesktopTask));
    if not TaskSpecified(FirewallTask) then
    begin
      if NeverPublished(InspectDirectory) then
        WizardSelectTasks(FirewallTask)
      else
        WizardSelectTasks('!' + FirewallTask);
    end;
  end;
  WizardForm.BackButton.Caption := CustomMessage('ChangeFolder');
  WizardForm.SelectTasksLabel.ShowAccelChar := False;
  WizardForm.SelectTasksLabel.Caption := CustomMessage('Location') + #13#10 + WizardDirValue;
  if not CanOfferContextMenu then
    WizardForm.SelectTasksLabel.Caption := WizardForm.SelectTasksLabel.Caption + #13#10#13#10 +
      CustomMessage('IntegrationUnavailable');
  Delta := WizardForm.SelectTasksLabel.AdjustHeight;
  WizardForm.TasksList.Top := WizardForm.TasksList.Top + Delta;
  WizardForm.TasksList.Height := WizardForm.TasksList.Height - Delta;
end;

function IntegrationNotice: String;
begin
  Result := '';
  case IntegrationOutcome of
    ioEnabled:
      if (PackageMode = 'classic') and IsWindows11OrNewer then
        Result := CustomMessage('ClassicHint');
    ioRestored: Result := CustomMessage('RestoredWarning');
    ioFailed: Result := CustomMessage('RegistrationWarning');
    ioRecoveryFailed:
      if IntegrationAction = iaRemove then
        Result := CustomMessage('RemovalWarning')
      else
        Result := CustomMessage('RecoveryWarning');
  end;
end;

function FirewallNotice: String;
begin
  Result := '';
  case FirewallSetup.Outcome of
    foPartial: Result := CustomMessage('FirewallPartial');
    foUnknown: Result := CustomMessage('FirewallUnknown');
    foFailed: Result := CustomMessage('FirewallWarning');
  else
    if FirewallSetup.PreservedBlock then
      Result := CustomMessage('FirewallPreservedBlock');
  end;
end;

procedure ShowCompletionNotice;
var
  Caption, ClickFinish, Notice, Firewall: String;
  Delta: Integer;
begin
  if WizardSilent() then
    Exit;
  Notice := IntegrationNotice;
  Firewall := FirewallNotice;
  if Firewall <> '' then
  begin
    if Notice <> '' then
      Notice := Notice + #13#10#13#10;
    Notice := Notice + Firewall;
  end;
  Caption := WizardForm.FinishedLabel.Caption;
  if (Notice = '') or (Pos(Notice, Caption) > 0) then
    Exit;
  ClickFinish := SetupMessage(msgClickFinish);
  // Insert before "Click Finish to exit Setup." so Inno's trailing newline above RunList stays intact.
  if (ClickFinish <> '') and (Pos(ClickFinish, Caption) > 0) then
    StringChangeEx(Caption, ClickFinish, Notice + #13#10#13#10 + ClickFinish, True)
  else
    Caption := TrimRight(Caption) + #13#10#13#10 + Notice + #13#10;
  WizardForm.FinishedLabel.Caption := Caption;
  Delta := WizardForm.FinishedLabel.AdjustHeight;
  if Delta <> 0 then
  begin
    WizardForm.RunList.Top := WizardForm.RunList.Top + Delta;
    if WizardForm.RunList.Height > Delta then
      WizardForm.RunList.Height := WizardForm.RunList.Height - Delta;
  end;
  Trace('completion_notice', 'shown=1');
end;

function ShouldSkipPage(PageID: Integer): Boolean;
var
  Directory: TDirectoryRecord;
begin
  // The native picker sits before the options page. Only navigate to it via
  // Change location, keeping Inno's path validation and folder browser intact.
  Result := False;
  if PageID = wpSelectDir then
  begin
    Directory := InspectDirectory;
    Result := (WizardForm.CurPageID <> wpSelectTasks) or
      not (Directory.Ownership in [owUnregistered, owMissing, owRebuilding]);
  end;
  if (PageID = wpFinished) and (CommitFailure <> cfNone) then
    Result := True;
end;

procedure CurPageChanged(CurPageID: Integer);
begin
  if CurPageID = wpSelectTasks then
    ShowInstallOptions;
  if CurPageID = wpFinished then
    ShowCompletionNotice;
end;

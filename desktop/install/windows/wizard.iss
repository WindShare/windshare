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
  // Inno restores task selections automatically when returning from its folder picker.
  WizardForm.BackButton.Caption := CustomMessage('ChangeFolder');
  WizardForm.SelectTasksLabel.ShowAccelChar := False;
  WizardForm.SelectTasksLabel.Caption := CustomMessage('Location') + #13#10 + WizardDirValue;
  if not CanOfferContextMenu then
    WizardForm.SelectTasksLabel.Caption := WizardForm.SelectTasksLabel.Caption + #13#10#13#10 +
      CustomMessage('ClassicUnavailable');
  Delta := WizardForm.SelectTasksLabel.AdjustHeight;
  WizardForm.TasksList.Top := WizardForm.TasksList.Top + Delta;
  WizardForm.TasksList.Height := WizardForm.TasksList.Height - Delta;
end;

#ifndef SparsePackage
procedure ShowClassicWin11ContextMenuHint;
var
  Caption, ClickFinish: String;
  Delta: Integer;
begin
  if WizardSilent() or (not IsWindows11OrNewer) or (IntegrationOutcome <> ioEnabled) then
    Exit;
  Caption := WizardForm.FinishedLabel.Caption;
  if Pos(CustomMessage('ClassicHint'), Caption) > 0 then
    Exit;
  ClickFinish := SetupMessage(msgClickFinish);
  // Insert before "Click Finish to exit Setup." so Inno's trailing newline above RunList stays intact.
  if (ClickFinish <> '') and (Pos(ClickFinish, Caption) > 0) then
    StringChangeEx(Caption, ClickFinish, CustomMessage('ClassicHint') + #13#10#13#10 + ClickFinish, True)
  else
    Caption := TrimRight(Caption) + #13#10#13#10 + CustomMessage('ClassicHint') + #13#10;
  WizardForm.FinishedLabel.Caption := Caption;
  Delta := WizardForm.FinishedLabel.AdjustHeight;
  if Delta <> 0 then
  begin
    WizardForm.RunList.Top := WizardForm.RunList.Top + Delta;
    if WizardForm.RunList.Height > Delta then
      WizardForm.RunList.Height := WizardForm.RunList.Height - Delta;
  end;
  Trace('classic_hint', 'shown=1');
end;

#endif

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
      not (Directory.Ownership in [owUnregistered, owMissing]);
  end;
  if (PageID = wpFinished) and (CommitFailure <> cfNone) then
    Result := True;
end;

procedure CurPageChanged(CurPageID: Integer);
begin
  if CurPageID = wpSelectTasks then
    ShowInstallOptions;
#ifndef SparsePackage
  if CurPageID = wpFinished then
    ShowClassicWin11ContextMenuHint;
#endif
end;

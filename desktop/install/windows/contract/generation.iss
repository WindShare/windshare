function GenerationMode(const Name: String): String;
begin
  if Name = '' then
    Result := 'none'
  else
  begin
    Result := Copy(Name, Pos('-', Name) + 1, Length(Name));
    Result := Copy(Result, Pos('-', Result) + 1, Length(Result));
  end;
end;

function GenerationVersion(const Name: String): String;
begin
  Result := Copy(Name, 1, Pos('-', Name) - 1);
end;

function ValidGeneration(const Name: String): Boolean;
var
  Mode, Id, Version: String;
  I: Integer;
  Packed: Int64;
begin
  Result := False;
  Mode := GenerationMode(Name);
  if not ((Mode = 'classic') or (Mode = 'none') or (Mode = 'manifest') or (Mode = 'msix')) then
    Exit;
  Version := GenerationVersion(Name);
  if not StrToVersion(Version, Packed) then
    Exit;
  if VersionToStr(Packed) <> Version then
    Exit;
  Id := Copy(Name, Length(Version) + 2, Length(Name) - Length(Mode) - Length(Version) - 2);
  if Id = '' then
    Exit;
  for I := 1 to Length(Id) do
    if (Id[I] < '0') or (Id[I] > '9') then
      Exit;
  Result := True;
end;

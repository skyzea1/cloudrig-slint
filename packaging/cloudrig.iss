; CloudRig Windows Installer (Inno Setup 6)
; Per-user installation into %LOCALAPPDATA%\Programs\CloudRig (no UAC prompt,
; keeps in-app 1-click self-updater writable without elevation).

#ifndef MyAppVersion
  #define MyAppVersion "0.0.0"
#endif

#ifndef MyAppTag
  #define MyAppTag "v0.0.0"
#endif

[Setup]
AppId={{7B6F5C4A-8D2E-4C1B-9F3A-2E7D6C8B1A90}
AppName=CloudRig
AppVersion={#MyAppVersion}
AppVerName=CloudRig {#MyAppTag}
AppPublisher=CloudRig
AppPublisherURL=https://github.com/skyzea1/cloudrig-slint
AppSupportURL=https://github.com/skyzea1/cloudrig-slint/issues
AppUpdatesURL=https://github.com/skyzea1/cloudrig-slint/releases
DefaultDirName={localappdata}\Programs\CloudRig
DefaultGroupName=CloudRig
DisableProgramGroupPage=yes
PrivilegesRequired=lowest
ArchitecturesAllowed=x64compatible
ArchitecturesInstallIn64BitMode=x64compatible
OutputDir=..\release
OutputBaseFilename=cloudrig-setup-{#MyAppTag}
Compression=lzma2
SolidCompression=yes
WizardStyle=modern
LicenseFile=..\LICENSE
UninstallDisplayIcon={app}\cloudrig-slint-gui.exe
UninstallDisplayName=CloudRig
CloseApplications=yes
RestartApplications=no
AppMutex=CloudRigAppMutex
#ifdef MyAppIcon
SetupIconFile={#MyAppIcon}
#endif

[Languages]
Name: "english"; MessagesFile: "compiler:Default.isl"

[Tasks]
Name: "desktopicon"; Description: "{cm:CreateDesktopIcon}"; GroupDescription: "{cm:AdditionalIcons}"

[Files]
Source: "..\dist\cloudrig-slint-gui.exe"; DestDir: "{app}"; Flags: ignoreversion
Source: "..\dist\.env.example"; DestDir: "{app}"; Flags: ignoreversion
Source: "..\dist\README.md"; DestDir: "{app}"; Flags: ignoreversion

[Icons]
Name: "{autoprograms}\CloudRig"; Filename: "{app}\cloudrig-slint-gui.exe"; WorkingDir: "{app}"
Name: "{autodesktop}\CloudRig"; Filename: "{app}\cloudrig-slint-gui.exe"; WorkingDir: "{app}"; Tasks: desktopicon

[UninstallDelete]
Type: files; Name: "{app}\cloudrig-slint-gui.exe.old"
Type: files; Name: "{app}\*.old"
Type: files; Name: "{app}\cloudrig-slint-gui.exe.new"
Type: files; Name: "{app}\cloudrig-slint-gui.exe.SHA256SUMS.txt"
Type: files; Name: "{app}\cloudrig-slint-gui.exe.SHA256SUMS.txt.sig"
Type: filesandordirs; Name: "{localappdata}\CloudRig\bin"
Type: dirifempty; Name: "{localappdata}\CloudRig"

[Run]
Filename: "{app}\cloudrig-slint-gui.exe"; WorkingDir: "{app}"; Description: "{cm:LaunchProgram,CloudRig}"; Flags: nowait postinstall skipifsilent

[Code]
const
  WIN_GENERIC_WRITE = $40000000;
  WIN_OPEN_EXISTING = 3;
  WIN_FILE_ATTRIBUTE_NORMAL = $80;
  WIN_INVALID_HANDLE_VALUE = $FFFFFFFF;
  WIN_ERROR_SHARING_VIOLATION = 32;

function WinCreateFile(
  lpFileName: string;
  dwDesiredAccess: LongWord;
  dwShareMode: LongWord;
  lpSecurityAttributes: LongWord;
  dwCreationDisposition: LongWord;
  dwFlagsAndAttributes: LongWord;
  hTemplateFile: THandle): THandle;
  external 'CreateFileW@kernel32.dll stdcall';

function WinCloseHandle(hObject: THandle): Integer;
  external 'CloseHandle@kernel32.dll stdcall';

function IsAnyExtractedBackendLocked(const BinDir: string): Boolean;
var
  FindRec: TFindRec;
  FileHandle: THandle;
begin
  Result := False;
  if FindFirst(BinDir + 'cloudrig-*.exe', FindRec) then
  begin
    try
      repeat
        if (FindRec.Attributes and FILE_ATTRIBUTE_DIRECTORY) = 0 then
        begin
          FileHandle := WinCreateFile(
            BinDir + FindRec.Name,
            WIN_GENERIC_WRITE,
            0,
            0,
            WIN_OPEN_EXISTING,
            WIN_FILE_ATTRIBUTE_NORMAL,
            0);
          if FileHandle <> WIN_INVALID_HANDLE_VALUE then
            WinCloseHandle(FileHandle)
          else if DLLGetLastError = WIN_ERROR_SHARING_VIOLATION then
          begin
            Result := True;
            Exit;
          end;
        end;
      until not FindNext(FindRec);
    finally
      FindClose(FindRec);
    end;
  end;
end;

function IsBackendProcessRunning(): Boolean;
var
  WbemLocator, WbemServices, Processes: Variant;
  BinDir, EscapedDir, Query: string;
begin
  Result := False;
  BinDir := ExpandConstant('{localappdata}\CloudRig\bin\');
  EscapedDir := BinDir;
  StringChangeEx(EscapedDir, '\', '\\', True);
  StringChangeEx(EscapedDir, '''', '\''', True);
  Query :=
    'SELECT ProcessId FROM Win32_Process WHERE Name LIKE ''cloudrig-%.exe'' ' +
    'AND ExecutablePath LIKE ''' + EscapedDir + '%''';
  try
    WbemLocator := CreateOleObject('WbemScripting.SWbemLocator');
    WbemServices := WbemLocator.ConnectServer('.', 'root\CIMV2');
    Processes := WbemServices.ExecQuery(Query);
    if not VarIsNull(Processes) and (Processes.Count > 0) then
    begin
      Result := True;
      Exit;
    end;
  except
    // Fall through to direct file-lock check if WMI is unavailable.
  end;
  Result := IsAnyExtractedBackendLocked(BinDir);
end;

function PromptCloseBackendProcesses(const ActionName: string): Boolean;
var
  PromptResult: Integer;
begin
  Result := True;
  while IsBackendProcessRunning() do
  begin
    PromptResult := SuppressibleMsgBox(
      'CloudRig has an active background process (cloudrig-*.exe) running from ' +
      ExpandConstant('{localappdata}\CloudRig\bin') + '.' + #13#10#13#10 +
      'Please wait for the active cloud operation to finish or close CloudRig, then click Retry to continue ' +
      ActionName + ', or Cancel to exit.',
      mbError, MB_RETRYCANCEL, IDCANCEL);
    if PromptResult = IDCANCEL then
    begin
      Result := False;
      Exit;
    end;
  end;
end;

function InitializeSetup(): Boolean;
begin
  Result := PromptCloseBackendProcesses('setup');
end;

function InitializeUninstall(): Boolean;
begin
  Result := PromptCloseBackendProcesses('uninstall');
end;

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

[Run]
Filename: "{app}\cloudrig-slint-gui.exe"; WorkingDir: "{app}"; Description: "{cm:LaunchProgram,CloudRig}"; Flags: nowait postinstall skipifsilent

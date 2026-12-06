# Croc GUI

Croc GUI sends and fetches files on Windows, Linux, and macOS. It opens a desktop dashboard and stays available in the tray or menu bar after you close either window.

## Install and pair

1. Extract the archive for your OS and architecture. Keep the bundled executables together. Open **crocgui.exe** on Windows, **Croc GUI.app** on macOS, or **crocgui** on Linux. On Linux, the tray needs a desktop with StatusNotifierItem support. The dashboard also has a Quit button under **Settings**.
2. Open **Pair device** on both computers. Exchange invites, review each device’s name and fingerprint, and approve it on each computer. **Full read access** and **Allow remote updates** are checked for new pairings. You can turn either off before approval or later in **Manage access**. Nearby devices appear on the same LAN, and the invite exchange also works remotely.
3. To use the existing relay across networks, enter the same relay address and password on both devices in **Settings**. Select **Test relay** to check the control port, data ports, and a small file transfer. Croc GUI automatically prefers LAN when both devices are reachable directly.

Drop files or folders onto a paired device in the dashboard, or use the native file and folder pickers. Click the tray icon to open **Quick Drop**, a borderless popup that stays open while you switch to your file manager. Select an online peer and drop files in either order. The transfer starts as soon as both are set. Click the tray icon again, use the close button, or press Escape to dismiss the popup.

For both sends and fetches, the sender reads the original files in place. The receiving drive needs free space for the incoming files. It writes them to a temporary folder in the configured receive location and publishes a unique transfer folder after the transfer completes. The default location is **Downloads/Croc GUI**.

The transfer queue shows the bytes processed out of the total payload size. **Resumed with** shows how many bytes croc reused from the receiver. Croc can reuse partial files when it reconnects within an active attempt. Clicking **Retry** after a task ends starts a fresh attempt.

**Full read access** lets a paired peer browse, fetch, and request copies of readable files on this device. You can revoke it in **Manage access**. The file browser excludes symbolic links, special files, app data, and croc-protected paths. Both transfer endpoints must remain online for a transfer.

To copy between two peers, pair your dashboard with both devices and pair the two devices with each other. Browse the source, select files or folders, and choose **Copy to…**. The source sends straight to the destination’s receive folder. The dashboard shows progress and can cancel or retry the copy. Closing it leaves the two peers transferring. This works in the web dashboard with `--no-tray`, including when both peers run in WSL. Update your dashboard and the source to a release with **Copy to…** support.

LAN discovery uses mDNS on the local segment. Direct connections require inbound TCP access to the companion and to the bundled croc sender on that network. If those connections are blocked and both devices can reach the configured relay, Croc GUI uses the relay instead. Use the private-network firewall rules for the two executables on Windows.

Discovery prefers LAN interfaces, including the local WSL virtual switch. ZeroTier, Clash TUN, and other recognized tunnels are used for multicast discovery only when no regular multicast interface is available. A direct LAN connection takes priority over a tunnel connection to the same peer.

## Update

Open **Settings → Updates → Check for updates**. Croc GUI selects the GitHub release archive for your OS and architecture, verifies GitHub’s SHA-256 digest, and installs it when you choose **Install and restart**. Finish active transfers first. The installation directory must be writable by your account.

Updates use the public [Croc GUI releases](https://github.com/zzj0311/croc-gui/releases) and work with the **GitHub release token** field empty. If you previously saved a token, select **Clear saved token** and save your settings.

To allow a paired computer to trigger an update, select it on the receiving device and enable **Manage access → Allow remote updates**. On the controlling computer, select the receiving device, then choose **Update device → Install latest and restart**. Starting with v0.2.7 on both devices, the controller downloads and caches the package for the receiver's OS and architecture, and sends it over croc. The receiver verifies the GitHub Actions attestation and archive checksum offline. Save any GitHub token on the controller. Older peers use their existing GitHub updater to get to v0.2.7.

The cache keeps the latest downloaded package per platform. When GitHub is unreachable or rate-limited, the controller can still deliver a verified cached version that is newer than the receiving device. Finish active transfers on the peer before installing.

## Build

Use Go 1.27.4. Build an archive from the project root. The packaging command builds the Wails desktop app and bundles the croc 11.6.8 CLI with an overlay for in-place sends and byte counts.

```sh
go run ./cmd/package
go run ./cmd/package -target linux/amd64
go run ./cmd/package -target darwin/arm64
```

Builds support Windows, Linux, and macOS on amd64 and arm64. Archives go in `dist/`. Building on macOS ad-hoc signs the app locally. The archives are development builds without a distribution signature or notarization.

The desktop windows use your platform WebView. Windows uses WebView2, macOS uses the system WebKit, and Linux uses GTK4 with WebKitGTK 6.0. The Go workflow checks pushes and pull requests and publishes six ZIP archives when a stable version tag is pushed.

On this Windows workspace, keep build caches and packaging output outside the synced checkout. In PowerShell, use the following project-specific paths.

```powershell
$env:GOPATH = 'G:\build\croGui\gopath'
$env:GOCACHE = 'G:\build\croGui\gocache'
& 'G:\build\croGui\go\bin\go.exe' run ./cmd/package -out 'G:\build\croGui\dist'
```

For an isolated test instance, run the packaged executable with `-no-tray -state-dir /path/to/test-state`.

## Run the tests

```sh
go test ./...
```

Set `CROCGUI_TEST_CROC` and `CROCGUI_TEST_APP` to the absolute paths of the packaged executables to include the direct and stock-relay integration tests. They start local listeners with temporary data and compare SHA-256 hashes of received files.

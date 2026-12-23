# Croc GUI

Croc GUI sends and fetches files on Windows, Linux, and macOS. It opens a desktop dashboard and stays available in the tray or menu bar after you close either window.

## Install and pair

1. Extract the archive for your OS and architecture. Keep the bundled executables together. Open **crocgui.exe** on Windows, **Croc GUI.app** on macOS, or **crocgui** on Linux. On Linux, the tray needs a desktop with StatusNotifierItem support. The dashboard also has a Quit button under **Settings**.
2. Select a nearby computer and use **Pair device → Send pairing request**. On the receiving computer, compare the short code on both screens and accept the request. Across networks, create a **One-time code** on one device and enter it on the other. Select **Pair with an older Croc GUI** to use the earlier two-way invite workflow.
3. Enter the same relay address and password on both devices in **Settings**. **Test relay** checks the control port, data ports, and a small file transfer. Croc GUI prefers direct TCP and can exchange direct addresses over the authenticated relay. Set a fixed port with `--peer-listen :PORT` and enter the address in **Manage access** to reach a peer without LAN discovery.

In **Manage access → Add my peers**, select the paired devices to introduce to a new computer. Automatic pairing accepts a fresh one-time code or an introduction from any paired device. Set **Settings → Pairing requests → Ask every time** to require approval. An introduced device can receive only the read and update permissions the receiving computer has granted to the introducer, and existing permissions are preserved.

Drop files or folders onto a paired device in the dashboard, or use the native file and folder pickers. Click the tray icon to open **Quick Drop**, a borderless popup that stays open while you switch to your file manager. Select an online peer and drop files in either order. The transfer starts as soon as both are set. Click the tray icon again, use the close button, or press Escape to dismiss the popup.

For both sends and fetches, the sender reads the original files in place. The receiving drive needs free space for the incoming files. It writes them to a temporary folder in the configured receive location and publishes a unique transfer folder after the transfer completes. The default location is **Downloads/Croc GUI**.

Use **Save to…** on the client that starts a send, fetch, or peer copy to change where the receiver saves the transfer. The dialog opens a folder-only view. Save to puts the original files and folder tree directly in the chosen folder and stops if an item there already has the same name. The same button can move a completed transfer once while it is in the transfer list. For sends and peer copies, the receiving device’s **Full read access** grant also allows the initiating peer to choose a save folder for its transfers. A move to another drive finishes copying and verifying the files before Croc GUI removes the original.

The transfer queue shows the bytes processed out of the total payload size. **Resumed with** shows how many bytes croc reused from the receiver. With resume support on both endpoints, the receiving device keeps partial files after a failure, cancellation, or restart. Use **Retry** on the device that started the send, fetch, or peer copy. If the source changed, select the files again. Croc checks the full file digest before publishing resumed files.

Inactive partials expire seven days after the last attempt stops. Use **Transfers → Clear saved partials** on the receiving device to free that space immediately. After cleanup, Retry downloads the payload again.

**Full read access** lets a paired peer browse, fetch, and request copies of readable files on this device. You can revoke it in **Manage access**. The file browser excludes symbolic links, special files, app data, and croc-protected paths. Both transfer endpoints must remain online for a transfer.

To copy between two peers, pair your dashboard with both devices and pair the two devices with each other. Browse the source, select files or folders, and choose **Copy to…**. The source sends straight to the destination’s receive folder. The dashboard shows progress and can cancel or retry the copy. Closing it leaves the two peers transferring. This works in the web dashboard with `--no-tray`, including when both peers run in WSL. Update your dashboard and the source to a release with **Copy to…** support.

Remote files opens at the sharing device’s account home until it has a shared Home. **Full read access** also lets a paired peer use **Set as Home** and change which files, folders, or volumes appear to everyone browsing the device. Turn on **Show hidden** to see hidden entries. Hidden locations remain reachable by path.

Use **Find**, `Ctrl+F`, or `Cmd+F` to search names in the current folder or Volumes view, including entries beyond the first page. Use the breadcrumb to enter an absolute folder path or `~`, or select **Volumes** to browse a drive root.

Choose **Preview** or press **Space** on a focused file row or a single visible checked file. **Escape** closes the preview. The dashboard supports UTF-8 and UTF-16 text, PNG, JPEG, GIF, and WebP from updated peers. The default limit is under 10 MB. Change the limit in Settings or set it to 0 to disable previews. The viewing companion keeps completed previews privately for up to 30 minutes, and rechecks access and the file on the sharing device before reusing them.

LAN discovery uses mDNS on the local segment. Direct transfers use the companion's TCP connection and temporary croc file-data ports. If the receiver cannot reach the sender's file-data ports, an up-to-date receiver can host the ports and let the sender connect outbound. This supports one-way paths such as WSL behind NAT. If neither direction works, Croc GUI can use the configured relay. Use the private-network firewall rules for the two executables on Windows.

Transfer history shows the payload path separately from the device badge. Above croc’s native transfer-size threshold, a relay-backed job can move its file data over direct UDP using Tailcat. It can use a public DERP relay while negotiating or when a direct UDP path is unavailable. Failed setup and older clients use the existing croc relay.

### Headless Linux startup

Extract the package into a permanent folder owned by the Linux account that should run it. Install and start the user service from that folder:

```sh
./crocgui --install-user-service
systemctl --user enable --now crocgui.service
```

Pass the same `--state-dir`, `--peer-listen`, and optional `--croc` you already use to the install command. Stop the manually launched instance before starting its service. To start at boot and continue after logout, enable lingering for this account with `loginctl enable-linger "$USER"`. The dashboard stays on loopback and its current URL is in the state directory’s `launcher.json`. In WSL the distribution must be running with systemd enabled. Check **Headless startup** in Settings or run `systemctl --user status crocgui.service`.

Discovery prefers LAN interfaces, including the local WSL virtual switch. ZeroTier, Clash TUN, and other recognized tunnels are used for multicast discovery only when no regular multicast interface is available. A direct LAN connection takes priority over a tunnel connection to the same peer.

## Update

Open **Settings → Updates → Check for updates**. Croc GUI selects the GitHub release archive for your OS and architecture, verifies GitHub’s SHA-256 digest, and installs it when you choose **Install and restart**. Finish active transfers first. The installation directory must be writable by your account.

Updates use the public [Croc GUI releases](https://github.com/zzj0311/croc-gui/releases) and work with the **GitHub release token** field empty. If you previously saved a token, select **Clear saved token** and save your settings.

To allow a paired computer to trigger an update, select it on the receiving device and enable **Manage access → Allow remote updates**. On the controlling computer, select the receiving device, then choose **Update device → Install latest and restart**. Starting with v0.2.7 on both devices, the controller downloads and caches the package for the receiver's OS and architecture, and sends it over croc. The receiver verifies the GitHub Actions attestation and archive checksum offline. Save any GitHub token on the controller. Older peers use their existing GitHub updater to get to v0.2.7.

The update cache keeps one release version across platforms. When GitHub is unreachable or rate-limited, the controller can still deliver a verified, unexpired package that is newer than the receiving device. Finish active transfers on the peer before installing.

Choose **Update online peers** in the Devices sidebar to update the currently connected paired devices one at a time. The batch keeps running after the dashboard closes. Open **Update results** to see which devices restarted into the update. Devices with active transfers are skipped and can be retried after their transfers finish.

Complete packages expire seven days after download. Interrupted downloads expire seven days after their last progress. Use **Resume download** in Settings or **Update device** to continue. After a restart, Croc GUI waits for you to resume. It checks the release again and verifies the completed archive before installing or sending it.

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

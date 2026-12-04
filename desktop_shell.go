//go:build desktop

package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
)

func prepareDesktop(ctx context.Context, a *api, hidden bool) (func() error, error) {
	app := application.New(application.Options{
		Name:   "Croc GUI",
		Assets: application.AssetOptions{Handler: a.makeHandler(true)},
		Windows: application.WindowsOptions{
			WebviewUserDataPath: filepath.Join(a.store.dir, "webview"),
		},
	})
	mainWindow := app.Window.NewWithOptions(application.WebviewWindowOptions{
		Title: "Croc GUI", URL: "/", Width: 1240, Height: 820, MinWidth: 460, MinHeight: 470,
		Hidden: hidden, EnableFileDrop: true,
	})
	quickWindow := app.Window.NewWithOptions(application.WebviewWindowOptions{
		Title: "Croc GUI Quick Drop", URL: "/quick.html", Width: 380, Height: 360,
		Hidden: true, AlwaysOnTop: true, EnableFileDrop: true,
	})
	controls := &desktopControls{
		show:  func() { mainWindow.Show(); mainWindow.Focus() },
		quick: &quickDrop{send: a.jobs.sendPaths},
		pick: func(folder bool) ([]string, error) {
			dialog := app.Dialog.OpenFile().CanChooseDirectories(folder).CanChooseFiles(!folder)
			if folder {
				return dialog.SetTitle("Choose folders to send").PromptForMultipleSelection()
			}
			return dialog.SetTitle("Choose files to send").PromptForMultipleSelection()
		},
	}
	a.desktop = controls
	for _, window := range []*application.WebviewWindow{mainWindow, quickWindow} {
		window.RegisterHook(events.Common.WindowClosing, func(event *application.WindowEvent) {
			if ctx.Err() == nil {
				event.Cancel()
				window.Hide()
			}
		})
	}
	mainWindow.OnWindowEvent(events.Common.WindowFilesDropped, func(event *application.WindowEvent) {
		details := event.Context()
		peer := controls.selectedPeer()
		if target := details.DropTargetDetails(); target != nil {
			if id, ok := strings.CutPrefix(target.ElementID, "peer-drop-"); ok {
				peer = id
			}
		}
		if _, err := a.jobs.sendPaths(peer, details.DroppedFiles()); err != nil {
			data, _ := json.Marshal(err.Error())
			mainWindow.ExecJS("window.crocDesktopNotice?.(" + string(data) + ")")
		}
	})
	quickWindow.OnWindowEvent(events.Common.WindowFilesDropped, func(event *application.WindowEvent) {
		controls.quick.drop(event.Context().DroppedFiles())
	})
	showQuick := func() {
		controls.quick.reset()
		quickWindow.Show()
		quickWindow.Focus()
	}
	tray := app.SystemTray.New()
	tray.SetIcon(trayIcon())
	tray.SetTooltip("Croc GUI")
	tray.AttachWindow(quickWindow)
	tray.OnClick(showQuick)
	menu := app.NewMenu()
	menu.Add("Quick Drop").OnClick(func(*application.Context) { showQuick() })
	menu.Add("Open Croc GUI").OnClick(func(*application.Context) { controls.show() })
	menu.Add("Quit").OnClick(func(*application.Context) { a.quit() })
	tray.SetMenu(menu)
	return func() error {
		stop := context.AfterFunc(ctx, app.Quit)
		defer stop()
		return app.Run()
	}, nil
}

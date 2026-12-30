// PC Access lets Home Assistant switch a Windows user account on and off.
// Double-click to install, change or remove it.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"

	"pcaccess/agent"
)

const (
	serviceName = "PCAccess"
	exeName     = "pcaccess.exe"
)

func installDir() string {
	dir, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, 0)
	if err != nil {
		dir = `C:\Program Files`
	}
	return filepath.Join(dir, "PC Access")
}

func configPath() string { return filepath.Join(installDir(), "config.json") }

func loadConfig() (c agent.Config, err error) {
	b, err := os.ReadFile(configPath())
	if err == nil {
		err = json.Unmarshal(b, &c)
	}
	return c, err
}

type service struct{}

func (service) Execute(_ []string, req <-chan svc.ChangeRequest, st chan<- svc.Status) (bool, uint32) {
	st <- svc.Status{State: svc.StartPending}
	cfg, err := loadConfig()
	if err != nil {
		log.Printf("config: %v", err)
		return true, 1
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		agent.Run(ctx, cfg, winAccount{cfg.User, cfg.SignOut})
	}()
	st <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	for r := range req {
		switch r.Cmd {
		case svc.Interrogate:
			st <- r.CurrentStatus
		case svc.Stop, svc.Shutdown:
			st <- svc.Status{State: svc.StopPending}
			cancel()
			<-done
			return false, 0
		}
	}
	cancel()
	return false, 0
}

func main() {
	if isService, _ := svc.IsWindowsService(); isService {
		path := filepath.Join(installDir(), "pcaccess.log")
		if fi, err := os.Stat(path); err == nil && fi.Size() > 1<<20 {
			os.Rename(path, path+".old")
		}
		if f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
			log.SetOutput(f)
		}
		if err := svc.Run(serviceName, service{}); err != nil {
			log.Fatal(err)
		}
		return
	}

	if !windows.GetCurrentProcessToken().IsElevated() {
		exe, err := os.Executable()
		if err == nil {
			verb, _ := windows.UTF16PtrFromString("runas")
			file, _ := windows.UTF16PtrFromString(exe)
			err = windows.ShellExecute(0, verb, file, nil, nil, windows.SW_SHOWNORMAL)
		}
		if err != nil {
			fmt.Println("This needs administrator rights:", err)
			ask("Press Enter to close", "")
		}
		return
	}
	if err := menu(); err != nil {
		fmt.Println("\nFAILED:", err)
	}
	ask("\nPress Enter to close", "")
}

package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
	"golang.org/x/term"

	"pcaccess/agent"
)

var stdin = bufio.NewReader(os.Stdin)

func ask(prompt, def string) string {
	if def != "" {
		prompt += " [" + def + "]"
	}
	fmt.Print(prompt + ": ")
	s, _ := stdin.ReadString('\n')
	if s = strings.TrimSpace(s); s == "" {
		return def
	}
	return s
}

func askPassword(prompt string) (string, error) {
	fmt.Print(prompt + " (hidden): ")
	b, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Println()
	return string(b), err
}

func menu() error {
	fmt.Print("PC Access - switch a Windows user on and off from Home Assistant\n\n")
	old, err := loadConfig()
	if err != nil {
		return install(agent.Config{})
	}
	fmt.Printf("Installed, controlling user %q.\n  1  Change settings or update\n  2  Uninstall\n", old.User)
	switch ask("Choose", "1") {
	case "1":
		return install(old)
	case "2":
		return uninstall(old)
	}
	return errors.New("unknown choice")
}

func pickUser() (string, error) {
	users, err := listUsers()
	if err != nil {
		return "", err
	}
	fmt.Println("Users on this PC:")
	for i, u := range users {
		note := ""
		if u.Admin {
			note += "  (administrator)"
		}
		if !u.Enabled {
			note += "  (disabled)"
		}
		fmt.Printf("  %d  %s%s\n", i+1, u.Name, note)
	}
	n, err := strconv.Atoi(ask("Number of the user to control", ""))
	if err != nil || n < 1 || n > len(users) {
		return "", errors.New("no such user")
	}
	u := users[n-1]
	if err := checkOtherAdmin(u.Name); err != nil {
		return "", err
	}
	if u.Admin {
		fmt.Printf("\nWARNING: %s is an administrator and can remove this app while signed in.\nMake it a standard user in Settings > Accounts > Other users.\n", u.Name)
		if !strings.EqualFold(ask("Continue anyway? (y/n)", "n"), "y") {
			return "", errors.New("cancelled")
		}
	}
	return u.Name, nil
}

func install(old agent.Config) error {
	c := old
	var err error
	if c.User == "" {
		if c.User, err = pickUser(); err != nil {
			return err
		}
		pc, err := windows.ComputerName()
		if err != nil {
			return err
		}
		c.ID = agent.Slug(pc + "_" + c.User)
		name := []rune(c.User)
		name[0] = unicode.ToUpper(name[0])
		c.DeviceName = string(name) + " computer"
	}
	c.DeviceName = ask("\nDevice name in Home Assistant", c.DeviceName)

	host := strings.TrimSuffix(strings.TrimPrefix(c.Broker, "tcp://"), ":1883")
	if host = ask("Home Assistant IP address", host); host == "" {
		return errors.New("an address is required")
	}
	if !strings.Contains(host, ":") {
		host += ":1883"
	}
	c.Broker = "tcp://" + host
	c.Username = ask("MQTT username", c.Username)
	pw, err := askPassword("MQTT password")
	if err != nil {
		return err
	}
	if pw != "" || old.Password == "" {
		c.Password = pw
	}

	def := "1"
	if c.SignOut {
		def = "2"
	}
	fmt.Println("\nWhen access is switched off while the user is signed in:\n  1  Lock: back to the sign-in screen, open programs are kept\n  2  Sign out: programs are closed, unsaved work is lost")
	c.SignOut = ask("Choose", def) == "2"

	fmt.Print("\nChecking the MQTT connection... ")
	if err := c.TestConnection(); err != nil {
		return fmt.Errorf("cannot connect to %s: %w", c.Broker, err)
	}
	fmt.Println("ok")

	if err := removeService(); err != nil {
		return err
	}
	if err := os.MkdirAll(installDir(), 0o755); err != nil {
		return err
	}
	target := filepath.Join(installDir(), exeName)
	if err := copySelf(target); err != nil {
		return err
	}
	if err := writeConfig(c); err != nil {
		return err
	}
	if err := createService(target); err != nil {
		return err
	}
	fmt.Printf("\nInstalled. %q now appears in Home Assistant under Settings > Devices & services > MQTT.\n", c.DeviceName)
	return nil
}

func uninstall(c agent.Config) error {
	if err := removeService(); err != nil {
		return err
	}
	if err := (winAccount{name: c.User}).SetEnabled(true); err != nil {
		return err
	}
	fmt.Printf("%s can sign in again.\n", c.User)
	if err := c.RemoveFromHA(); err != nil {
		fmt.Printf("Could not remove the device from Home Assistant (%v). Delete it there by hand.\n", err)
	}
	if err := os.Remove(configPath()); err != nil {
		return err
	}
	if os.RemoveAll(installDir()) != nil {
		fmt.Printf("You can delete the folder %s yourself.\n", installDir())
	}
	fmt.Println("Uninstalled.")
	return nil
}

func copySelf(target string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	a, err := os.Stat(self)
	if err != nil {
		return err
	}
	if b, err := os.Stat(target); err == nil && os.SameFile(a, b) {
		return nil
	}
	in, err := os.Open(self)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(target)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// writeConfig stores the settings where only SYSTEM and administrators can read
// them: the file holds the MQTT password.
func writeConfig(c agent.Config) error {
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(configPath(), nil, 0o600); err != nil {
		return err
	}
	sys, err := windows.GetSystemDirectory()
	if err != nil {
		return err
	}
	// Close the file to others before the password goes in.
	out, err := exec.Command(filepath.Join(sys, "icacls.exe"), configPath(), "/inheritance:r",
		"/grant:r", "*S-1-5-18:F", "*S-1-5-32-544:F").CombinedOutput()
	if err != nil {
		return fmt.Errorf("protect config: %w: %s", err, out)
	}
	return os.WriteFile(configPath(), b, 0o600)
}

func createService(exe string) error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.CreateService(serviceName, exe, mgr.Config{
		DisplayName: "PC Access",
		Description: "Lets Home Assistant allow or block a user account on this PC.",
		StartType:   mgr.StartAutomatic,
	})
	if err != nil {
		return fmt.Errorf("create service: %w", err)
	}
	defer s.Close()
	restart := mgr.RecoveryAction{Type: mgr.ServiceRestart, Delay: 5 * time.Second}
	if err := s.SetRecoveryActions([]mgr.RecoveryAction{restart, restart, restart}, 86400); err != nil {
		return err
	}
	if err := s.Start(); err != nil {
		return fmt.Errorf("start service: %w", err)
	}
	return nil
}

// removeService stops and deletes the service, if there is one, and waits until
// it is gone.
func removeService() error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(serviceName)
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return nil
	} else if err != nil {
		return err
	}
	s.Control(svc.Stop) // fails when already stopped
	for i := 0; ; i++ {
		st, err := s.Query()
		if err != nil || st.State == svc.Stopped {
			break
		}
		if i == 100 {
			s.Close()
			return errors.New("the service does not stop")
		}
		time.Sleep(200 * time.Millisecond)
	}
	err = s.Delete()
	s.Close()
	if err != nil {
		return err
	}
	for i := 0; i < 50; i++ {
		s, err := m.OpenService(serviceName)
		if err != nil {
			return nil
		}
		s.Close()
		time.Sleep(200 * time.Millisecond)
	}
	return errors.New("the old service is still being removed: close the Services window and try again")
}

package main

import (
	"errors"
	"fmt"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	netapi32           = windows.NewLazySystemDLL("netapi32.dll")
	wtsapi32           = windows.NewLazySystemDLL("wtsapi32.dll")
	procNetUserSetInfo = netapi32.NewProc("NetUserSetInfo")
	procWTSDisconnect  = wtsapi32.NewProc("WTSDisconnectSession")
	procWTSLogoff      = wtsapi32.NewProc("WTSLogoffSession")
)

const (
	ufAccountDisable   = 0x0002
	filterNormal       = 0x0002
	privAdmin          = 2
	errorMoreData      = 234
	maxPreferredLength = 0xFFFFFFFF
)

// userInfo1 is USER_INFO_1.
type userInfo1 struct {
	name, password *uint16
	passwordAge    uint32
	priv           uint32
	homeDir        *uint16
	comment        *uint16
	flags          uint32
	scriptPath     *uint16
}

type localUser struct {
	Name    string
	Admin   bool
	Enabled bool
}

func listUsers() ([]localUser, error) {
	var out []localUser
	var resume uint32
	for {
		var buf *byte
		var n, total uint32
		err := windows.NetUserEnum(nil, 1, filterNormal, &buf, maxPreferredLength, &n, &total, &resume)
		more := errors.Is(err, windows.Errno(errorMoreData))
		if err != nil && !more {
			return nil, fmt.Errorf("list users: %w", err)
		}
		if buf != nil {
			for _, u := range unsafe.Slice((*userInfo1)(unsafe.Pointer(buf)), n) {
				out = append(out, localUser{windows.UTF16PtrToString(u.name), u.priv == privAdmin, u.flags&ufAccountDisable == 0})
			}
			windows.NetApiBufferFree(buf)
		}
		if !more {
			return out, nil
		}
	}
}

// winAccount implements agent.Account.
type winAccount struct {
	name    string
	signOut bool
}

func (a winAccount) flags() (uint32, error) {
	name, err := windows.UTF16PtrFromString(a.name)
	if err != nil {
		return 0, err
	}
	var buf *byte
	if err := windows.NetUserGetInfo(nil, name, 1, &buf); err != nil {
		return 0, fmt.Errorf("read account %s: %w", a.name, err)
	}
	defer windows.NetApiBufferFree(buf)
	return (*userInfo1)(unsafe.Pointer(buf)).flags, nil
}

func (a winAccount) Enabled() (bool, error) {
	f, err := a.flags()
	return f&ufAccountDisable == 0, err
}

// checkOtherAdmin makes sure that disabling name cannot lock everyone out.
func checkOtherAdmin(name string) error {
	users, err := listUsers()
	if err != nil {
		return err
	}
	for _, u := range users {
		if u.Admin && u.Enabled && !strings.EqualFold(u.Name, name) {
			return nil
		}
	}
	return fmt.Errorf("refusing to disable %s: this PC has no other enabled administrator", name)
}

func (a winAccount) SetEnabled(enabled bool) error {
	f, err := a.flags()
	if err != nil {
		return err
	}
	if enabled {
		f &^= ufAccountDisable
	} else {
		if err := checkOtherAdmin(a.name); err != nil {
			return err
		}
		f |= ufAccountDisable
	}
	name, err := windows.UTF16PtrFromString(a.name)
	if err != nil {
		return err
	}
	// Level 1008 changes the flags only.
	r, _, _ := procNetUserSetInfo.Call(0, uintptr(unsafe.Pointer(name)), 1008, uintptr(unsafe.Pointer(&f)), 0)
	if r != 0 {
		return fmt.Errorf("change account %s: %w", a.name, windows.Errno(r))
	}
	return nil
}

func (a winAccount) sid() (*windows.SID, error) {
	// Qualified with the PC name: a bare name can resolve to the PC itself
	// when both are called the same.
	pc, err := windows.ComputerName()
	if err != nil {
		return nil, err
	}
	sid, _, _, err := windows.LookupSID("", pc+`\`+a.name)
	return sid, err
}

func (a winAccount) EndSessions() error {
	want, err := a.sid()
	if err != nil {
		return fmt.Errorf("find SID of %s: %w", a.name, err)
	}
	var list *windows.WTS_SESSION_INFO
	var n uint32
	if err := windows.WTSEnumerateSessions(0, 0, 1, &list, &n); err != nil {
		return fmt.Errorf("list sessions: %w", err)
	}
	defer windows.WTSFreeMemory(uintptr(unsafe.Pointer(list)))

	var errs []error
	for _, s := range unsafe.Slice(list, n) {
		if !a.signOut && s.State != windows.WTSActive {
			continue // already at the sign-in screen
		}
		var tok windows.Token
		if windows.WTSQueryUserToken(s.SessionID, &tok) != nil {
			continue // nobody signed in here
		}
		u, err := tok.GetTokenUser()
		tok.Close()
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !u.User.Sid.Equals(want) {
			continue
		}
		if !a.signOut {
			if r, _, _ := procWTSDisconnect.Call(0, uintptr(s.SessionID), 0); r != 0 {
				continue
			}
			// Falls through when Windows will not disconnect the session.
		}
		if r, _, e := procWTSLogoff.Call(0, uintptr(s.SessionID), 0); r == 0 {
			errs = append(errs, fmt.Errorf("end session %d: %w", s.SessionID, e))
		}
	}
	return errors.Join(errs...)
}

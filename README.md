# PC Access

A small Windows service that blocks or allows one Windows user from Home Assistant.

In Home Assistant it appears as one MQTT device with two entities:

- **Access** (switch): on = the user may use the PC, off = blocked. Works while the PC is off; it applies at the next start.
- **Status** (sensor): what the PC has really done: `allowed`, `blocked` or `error`. `unavailable` means the PC is off or offline.

Switching off disables the Windows account and sends a running session to the sign-in screen
(or signs it out, your choice at install). The service re-checks every 5 seconds. A block
survives restarts and does not need the network once it is set.

## Install

1. In Home Assistant: **Settings > People > Users > Add user**, for example `pcaccess`, with a
   long password, "Local access only" on and administrator off. Mosquitto accepts Home Assistant users.
2. Download `pcaccess.exe` from the [latest release](https://github.com/tilentravnik/pc-access/releases/latest)
   (or build it, see below) and copy it to the PC. Sign in as **yourself** (an administrator) and double-click it.
   It is not code-signed, so SmartScreen may ask: More info > Run anyway.
3. Pick the user, enter the Home Assistant address and the login from step 1.
4. Test: turn the switch off, check that Status says `blocked` and that the user cannot sign in. Turn it on again.

Run the exe again to change settings, update or uninstall. Uninstalling re-enables the user.

## What it depends on

- **The user must be a standard user**, not an administrator, or they can remove the service. The installer warns about this.
- **You need your own enabled administrator account** on the PC. The app refuses to block the last one.
- **Any Home Assistant user can flip the switch**, including the blocked person if they have a login.
  Home Assistant has no per-switch permissions; use an automation that turns it back off when that user turns it on.
- Only this one Windows account is blocked, not other accounts on the PC.

## If something is wrong

- Log: `C:\Program Files\PC Access\pcaccess.log` (settings are next to it, readable by administrators only).
- To unblock without Home Assistant, as administrator: stop the service, then enable the user:
  `sc stop PCAccess` and `net user <name> /active:yes`. The block returns when the service starts, if the switch is still off.

## Build and test (on any OS)

    go test ./agent
    GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o dist/pcaccess.exe .

`agent/` is the MQTT logic and is tested against a real in-memory broker. The `*_windows.go` files
(account, sessions, service, installer) can only be exercised on Windows.

## License

[MIT](LICENSE)

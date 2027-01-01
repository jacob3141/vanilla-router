# Changelog

Pre-releases: **not ready for production use**. See [the status](docs/architecture.md#15-status-what-has-been-tested-for-real).

## 0.0.21 (2027-01-01)

### Added

- Installing a server over the network (PXE): the router hands the boot medium to the one server you chose, nobody else gets an answer. With a remote management the router also starts the server, and the license for a virtual drive is no longer needed. Without one, you switch the server on and choose the network in its boot menu.
- After a start over the network everything happens on the page Servers: choosing the disk, progress, errors and the password. The server connects with the router by itself.
- The system disk of a new server can be mirrored on a second one (RAID 1), and the system can be limited to a part of the disk.

### Changed

- "Install anew" and "Provision with vanilla-server" start over the network. The virtual drive can still be chosen where the remote management has one.

### Fixed

- On a freshly installed router, SSH and the file share were switched off again if you had switched them on before the router had finished downloading the rest of the system.

## 0.0.20 (2026-12-30)

### Changed

- Page Servers: one card per server, below each other. The remote management is part of the card of its server, and a server that only has a remote management so far gets a card of its own.

### Fixed

- Starting the boot medium could fail with "The remote management could not be reached" if the remote management had closed an idle connection. The message now also names the cause.

## 0.0.19 (2026-12-30)

### Added

- Servers have tasks: Backup, Processing, or both. You choose them, together with the mode (on demand, off whenever idle, always on), while provisioning or connecting a server, and can change them later. New tasks take effect once you run `sudo vr-server setup` on the server.
- Jobs: servers with the task Processing do work that the router hands to them, as commands or as Docker containers. There is a queue with the output of every run, limits for processors, memory and time, and saved jobs with a schedule. The router switches the server on for a job. On the command line: `vrctl job`.
- Console: a terminal on the page Servers with the server's own login prompt. The router stores no credentials for it, and the server opens no port. It is off until you choose it for a server and allow it there with `sudo vr-server setup`.
- Load of the servers as bars and as lines over the last hour, six hours or day: processors, memory, network and disks.

### Changed

- New design of the web interface, light and dark, on computers and phones, with its own font (Inter).
- New logo: a scoop of vanilla ice cream in a cone of Wi-Fi arcs.
- The quick search also finds pages by their German names, and more texts are translated.
- Terminals in the web interface accept accents, dead keys and the keyboard of a phone.
- A server that was installed anew takes its old place when it connects again.
- Remote management: the button that starts the boot medium is now called "Provision with vanilla-server".

## 0.0.18 (2026-12-27)

### Added

- Servers: the new page Servers connects your own Ubuntu 26.04 servers through the small package `vanilla-server`. It shows load, memory, disks and waiting updates, switches a server on and off, and says what keeps it on. A server switches itself off once nobody is signed in, no file on its share is open, no program holds a lock and no update, disk check or backup is running. On the command line: `vrctl server`, and `vr-server status` or `vr-server hold 3h` on the server.
- Boot medium for servers: a small ISO for USB stick or virtual drive that installs Ubuntu Server 26.04 with `vanilla-server` from the internet on an empty computer (BIOS and UEFI with Secure Boot) and connects it with the router.
- Remote management: the router switches servers on and off through iLO, iDRAC and others (Redfish, or IPMI 2.0 for older ones) and starts the boot medium through their virtual drive. Some manufacturers want a license for the virtual drive.

### Changed

- A backup server with `vanilla-server` decides itself when to switch off after a backup. Backup servers without it work as before.

## 0.0.17 (2026-12-27)

### Added

- Backup servers: the new page Backup copies the settings, the file share and the containers to any number of Linux computers in the home network, on schedule and in versions. The router creates an SSH key per server, wakes the server by Wake-on-LAN and shuts it down again.
- Restore: every part of a backup can be brought back from the same page. With the recovery file a new router takes over everything from a broken one, even with other network ports.

### Changed

- `rsync` and `openssh-client` are now installed.

## 0.0.16 (2026-12-26)

### Fixed

- After a restart the file share could start before the home network port had its address and then could not be reached from the home network until it was restarted by hand.

## 0.0.15 (2026-11-21)

### Fixed

- 0.0.14 wrote an option that systemd-resolved does not know (`ReadEtcResolvConf`), which logged a warning at every start. It is gone after the next `vrctl apply` or change in the web interface.

## 0.0.14 (2026-11-21)

### Fixed

- Containers could not resolve names of the home network (such as `printer.home.arpa`), only names on the internet. The router now asks its own DNS server too (`/etc/resolv.conf` points to dnsmasq), and Docker forwards the questions of the containers there. Existing routers get this with the next `vrctl apply` or the next change in the web interface; running containers need a restart.
- After a restart the Smart Home service could start before the home network port existed and then had no network: all devices stayed offline until it was restarted by hand.

## 0.0.13 (2026-11-09)

### Added

- Network ports: a list of the physical ports with a role each (WAN, LAN, not used). A role can be changed while the router runs, with confirmation and automatic rollback. A port can make its LED blink.
- Routes and open ports have their own pages.
- Smart Home: devices can be switched, dimmed and moved to a position from the page, and rooms are arranged in a separate mode.
- Containers can be created, edited and updated with all their options, with a terminal, statistics and webhooks.
- Stacks from Compose files or Git with automatic updates, custom and application templates.
- Images, volumes including NFS and CIFS, Docker networks on any interface of the router, registries and events.

### Changed

- The Smart Home page is much more compact.
- `git` is now installed, for stacks from Git.

## 0.0.12 (2026-11-09)

### Fixed

- After an update the browser could keep showing the old web interface until a hard reload. It now checks every file with the router, and an open tab notices a new version: it reloads by itself, or shows a notice if something could be lost.

## 0.0.11 (2026-11-09)

### Fixed

- The traffic chart on the Overview page stayed empty, and the memory display stopped at the percentage, because an error interrupted every live update.

## 0.0.10 (2026-11-09)

### Added

- Smart Home: a new area that finds Shelly devices among the addresses the router knows, shows their state live and sorts them into rooms. Reading only so far.

## 0.0.9 (2026-11-09)

### Security

- **Images up to 0.0.8 set the password of the root account to `!` by mistake**, which allowed a login at the router's own console. Remote login as root was never possible. The update locks the account, and new images no longer have a password. If other people have physical access to your router, please update.

### Fixed

- The Firewall page no longer shows a card for fail2ban, which vanilla-router does not use.
- The online monitor showed every target as unreachable, because the system did not allow ping without privileges.

## 0.0.8 (2026-11-09)

### Changed

- Docker is now a dependency of the package, so routers installed from an older image get it through an update. It needs 0.0.7 first, which brings the package source.

## 0.0.7 (2026-11-09)

### Added

- File share: Samba (SMB3 with signing and encryption, home network only) and the file browser in the web interface, switched on in Settings. Off by default.
- Docker and the Containers page are part of the image. Docker does not touch the firewall.

## 0.0.6 (2026-11-08)

### Added

- SSH access can be switched on in the web interface (Settings), with public keys for the user admin. Without it an installed router had no way to a shell.

## 0.0.5 (2026-11-08)

**Untested pre-release.** It was published to get a working update path for bug fixes. Expect errors. The new access point feature has never run on a real radio.

### Added

- Stick creator for Windows: a program that downloads the image, checks it and writes the boot stick.
- Several access points with the router as their center (`docs/sdn-concept.md`): a new page "Access points" for Wi-Fi networks, pairing by comparing a code, a central channel plan, and a preview of what each access point receives. An access point is a PC with Ubuntu Server, this package and `vrctl ap enable`.
- Segments: guest and older-devices networks as VLANs with their own DHCP, DNS and firewall rules. Your switches must pass VLAN tags. A router without segments generates the same files as before.
- New services `vr-apd` on the router (TLS 1.3 with pinned keys, home network only) and `vr-ap` on an access point (rollback timer and health check after each change).
- Own signed package source for updates of vanilla-router itself (D-19).

### Changed

- English only for now: the assistant no longer asks for a language, the stick creator no longer follows the Windows language. A language setting comes to the web interface later.
- The image is a zip file.

### Fixed

- Online step: only Ubuntu's sources are read, an unreachable vanilla-router repository no longer blocks it.
- Installed system: package sources, working DNS and DHCP, settings survive a rollback.

### Known limits

- Access points: never tested with a real radio, a real access point or a VLAN switch. See `docs/webui-sdn-log.md`.
- The assistant does not detect the access point role yet, and the router's own Wi-Fi card is not part of the roaming network.
- The image and the package are **not signed**. Compare them with `SHA256SUMS` from this release page.
- Never tested on real router hardware, nor with a real PPPoE line.

## 0.0.2 (2026-11-06)

First release with a boot stick image and a complete installation, tested in a virtual machine. The stick holds a small base system of 1.2 GB, and the router fetches the rest of Ubuntu Server by itself once it is online.

### Added

- English as the source language everywhere, German selectable. The language follows the choice made in the assistant.
- Activity indicator with elapsed seconds whenever the assistant waits or installs.
- Boot stick image built with mkosi, `Bootloader=grub-signed` for Secure Boot.
- Small base system on the stick that also works without internet, for PPPoE lines. `vrctl complete` fetches the rest.
- Updates of vanilla-router itself from its own signed package source, installed automatically like Ubuntu's security updates, with a snapshot before and a health check after.
- Password, configuration and secrets survive the rollback of a broken update.
- Wi-Fi access point as an optional extension (F-WIFI, D-18): a Wi-Fi adapter in the router joins the home network, so addresses, names and firewall work as on a cable. The new page sets network name, password, band, channel, channel width, country and on/off, and shows the connected devices. Changes roll back without confirmation within 5 minutes. **Never tested with a real radio so far.**
- `hostapd` comes from Ubuntu's *universe* and is downloaded on request only if an adapter exists. Apt is limited to this one package from *universe*.

### Fixed

- `dnsmasq` did not start on an installed router, so there was no DHCP and no DNS.
- The installed router had no package sources, so it received no security updates.
- Installer: the final unmount failed with "target is busy" on the cgroup mount below `/sys`.
- Installer: the restart failed after unplugging the stick, because it needed `systemctl` from the stick.
- Boot stick: `sfdisk` was missing. The build now fails if a tool the installer needs is absent.
- Web interface and package: the source link pointed to a placeholder (AGPL section 13). It now points to the source of exactly this version.

### Changed

- Defaults are `en_US.UTF-8`, the `us` keyboard layout and UTC, until a language is chosen.
- Renamed to English: the file share's `.trash` folder and the `line_id`, `access_number` and `co_user` keys of the PPPoE settings in `config.json`. A configuration from 0.0.1 with these keys has to be entered again.

### Known limits

- The image and the package are **not signed**. Compare them with `SHA256SUMS` from this release page.
- Updates have been tested in a container and the rollback in a virtual machine, not yet an update from the published package source on a running router.
- Rollback after a broken update has only been tested with a fake system.
- Never tested on real router hardware, nor with a real PPPoE line.
- The stick creator for Windows is not part of this release: its download address and signing key are not decided yet. Write the image with Rufus, Etcher or `dd`.

## 0.0.1 (2026-11-05)

First publication: source and `.deb` package.

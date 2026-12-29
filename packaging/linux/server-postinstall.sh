#!/bin/sh
set -e
if ! getent passwd backupzit >/dev/null; then
    useradd --system --home-dir /var/lib/backupzit --shell /usr/sbin/nologin backupzit 2>/dev/null \
      || useradd --system --home-dir /var/lib/backupzit --shell /sbin/nologin backupzit
fi
mkdir -p /var/lib/backupzit/dist /var/lib/backupzit/update
chown -R backupzit:backupzit /var/lib/backupzit
chmod 750 /var/lib/backupzit
# Offer the bundled agent installers for download (keeps older ones). The
# folder is the service's, so the copy runs as the service user (S21): a
# link it placed there (also in place of the folder dist itself) leads
# nowhere that user could not write to anyway; as root, cp followed it.
as_service() {
    if command -v runuser >/dev/null 2>&1; then
        runuser -u backupzit -- "$@"
    else
        su -s /bin/sh backupzit -c 'exec "$@"' sh "$@"
    fi
}
if [ -d /usr/share/backupzit/dist ]; then
    as_service cp --remove-destination /usr/share/backupzit/dist/* /var/lib/backupzit/dist/ 2>/dev/null || true
fi
chown root:backupzit /etc/backupzit/server.env
chmod 640 /etc/backupzit/server.env
if command -v systemctl >/dev/null 2>&1; then
    systemctl daemon-reload || true
    # A console that runs has its database: a note left there is settled.
    if systemctl is-active -q backupzit-server.service; then rm -f /var/lib/backupzit-update/RESTORE-DATABASE.txt; fi
    # Not while a rollback has left its database empty: the console would set
    # itself up as a new installation at the next start (internal/update).
    if [ ! -e /var/lib/backupzit-update/RESTORE-DATABASE.txt ]; then
        systemctl enable backupzit-server.service >/dev/null 2>&1 || true
    fi
    # Updates requested in the web console are installed by a root helper.
    systemctl enable --now backupzit-update.path >/dev/null 2>&1 || true
    # An upgrade by hand (dpkg -i, rpm -U) runs the new version right away.
    systemctl try-restart backupzit-server.service >/dev/null 2>&1 || true
fi
# The BackupZit appliance (not other servers): the setup menu on its screen
# and hardened SSH, kernel and PostgreSQL settings. It is recognised by its
# first-start script, which its installer put where only root writes, never
# by a file in /var/lib/backupzit: that folder belongs to the console's
# service user (0.70 review P2).
if [ -x /usr/local/sbin/backupzit-firstboot ] && [ "$(stat -c %u /usr/local/sbin/backupzit-firstboot)" = 0 ]; then
    a=/usr/share/backupzit/appliance
    # The "first start done" mark moves to a folder only root may use.
    if [ -f /var/lib/backupzit/.appliance-ready ] && [ ! -e /var/lib/backupzit-appliance/ready ]; then
        install -d -m 0700 -o root -g root /var/lib/backupzit-appliance
        touch /var/lib/backupzit-appliance/ready
    fi
    rm -f /var/lib/backupzit/.appliance-ready
    install -m 0644 $a/backupzit-firstboot.service /etc/systemd/system/backupzit-firstboot.service
    install -m 0644 $a/backupzit-menu.sh /etc/profile.d/backupzit-menu.sh
    install -m 0440 $a/sudoers-backupzit-setup /etc/sudoers.d/backupzit-setup
    install -m 0644 $a/sysctl-backupzit.conf /etc/sysctl.d/90-backupzit-console.conf
    install -m 0644 $a/modprobe-backupzit.conf /etc/modprobe.d/60-backupzit.conf
    # PostgreSQL settings are not for everyone to read (Lynis DBS-1828).
    chmod o-rwx /etc/postgresql/*/main/*.conf 2>/dev/null || true
    sysctl -q -p /etc/sysctl.d/90-backupzit-console.conf 2>/dev/null || true
    # At every start: grow the root file system to an enlarged disk, and
    # write the login screen (it shows the initial password only until
    # admin's password is changed).
    install -m 0755 $a/backupzit-appliance-boot /usr/local/sbin/backupzit-appliance-boot
    install -m 0644 $a/backupzit-appliance-boot.service /etc/systemd/system/backupzit-appliance-boot.service
    install -m 0644 $a/backupzit-dns.path /etc/systemd/system/backupzit-dns.path
    install -m 0644 $a/backupzit-dns.service /etc/systemd/system/backupzit-dns.service
    # No ICMP timestamp answers (with nftables, part of new images).
    install -m 0644 $a/backupzit-icmp.service /etc/systemd/system/backupzit-icmp.service
    systemctl daemon-reload 2>/dev/null || true
    systemctl enable backupzit-icmp.service >/dev/null 2>&1 || true
    systemctl restart backupzit-icmp.service >/dev/null 2>&1 || true
    systemctl enable backupzit-appliance-boot.service >/dev/null 2>&1 || true
    systemctl enable --now backupzit-dns.path >/dev/null 2>&1 || true
    /usr/local/sbin/backupzit-appliance-boot dns >/dev/null 2>&1 || true
    if [ -f /var/lib/backupzit-appliance/ready ]; then
        /usr/local/sbin/backupzit-appliance-boot >/dev/null 2>&1 || true
    fi
    if [ -d /etc/ssh/sshd_config.d ]; then
        install -m 0644 $a/sshd-backupzit.conf /etc/ssh/sshd_config.d/50-backupzit.conf
        # Inside the installer (no host keys yet) sshd -t fails anyway: take
        # the file out only when it is what makes the check fail.
        if sshd -t 2>/dev/null; then
            systemctl reload ssh 2>/dev/null || systemctl reload sshd 2>/dev/null || true
        else
            mv /etc/ssh/sshd_config.d/50-backupzit.conf /etc/ssh/50-backupzit.conf.off
            if sshd -t 2>/dev/null; then
                rm -f /etc/ssh/50-backupzit.conf.off
            else
                mv /etc/ssh/50-backupzit.conf.off /etc/ssh/sshd_config.d/50-backupzit.conf
            fi
        fi
    fi
fi
echo "BackupZit server installed."
echo "1. Create a PostgreSQL database and user, then set BACKUPZIT_DB in /etc/backupzit/server.env"
echo "2. systemctl start backupzit-server"
echo "3. Open https://<this-host>:8443 (admin password: /var/lib/backupzit/initial-admin-password.txt)"

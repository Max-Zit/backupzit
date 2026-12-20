#!/bin/sh
# Stop the service on removal (deb: "remove", rpm: 0 remaining). Upgrades
# keep it: the new version's postinstall restarts it.
if [ "$1" = "remove" ] || [ "$1" = "0" ]; then
    if command -v systemctl >/dev/null 2>&1; then
        systemctl stop backupzit-repo.service >/dev/null 2>&1 || true
        systemctl disable backupzit-repo.service >/dev/null 2>&1 || true
    fi
fi
exit 0

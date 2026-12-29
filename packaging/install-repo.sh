#!/bin/sh
# Installs the BackupZit hardened repository on a Linux server of its own:
# backups stored there cannot be changed or deleted before their protection
# ends. It asks a few questions, checks the signature of the newest release
# and installs it. Run as root on Debian 12+, Ubuntu 22.04+, AlmaLinux /
# Rocky Linux 9+:
#
#   curl -fsSL https://github.com/Max-Zit/backupzit/releases/latest/download/install-repo.sh | sudo sh
#
# Options (sh -s -- OPTIONS when piped); without one the script asks:
#   --lock-days N      days every stored file is protected (default 30)
#   --data DIR         storage folder (default /srv/backupzit); disks are
#                      never formatted or mounted by this script
#   --port N           port of the service (default 8500)
#   --key NAME         name of the first access key (default console)
#   --quota SIZE       most data the key may store, e.g. 2T (default: no limit)
#   --hosts LIST       names and addresses for the certificate (comma separated)
#   --no-auto-updates  do not switch on automatic security updates of the system
#   --disable-ssh      switch SSH off at the end (you need the server's own
#                      screen and keyboard, or its VM console, afterwards)
#   --yes              ask nothing; use the options and the defaults
#   --version X        install release X instead of the newest one
#   --source URL       release location (default: the official GitHub releases)
#
# Running it again updates the program (as "backupzit-repo update" does) and
# changes no settings, keys or backups.
set -eu

SOURCE=https://github.com/Max-Zit/backupzit/releases
VERSION=""
LOCK_DAYS="" DATA="" PORT="" KEY="" QUOTA="" HOSTS=""
AUTO_UPDATES="" SSH_OFF="" YES=0
# Release signing keys (base64 Ed25519), as in internal/update.TrustedKeys.
KEYS="+ad/LUTVtGXwVv4qyca7QgmSErAbXTFmje1iWyFlmGo="
ENV=/etc/backupzit-repo/repo.env
# There from before the package is installed until the key was shown.
UNFINISHED=/etc/backupzit-repo/setup-unfinished
WORK=""
AGAIN=0 # 1: a run that broke off is done again

say() { printf '\033[1m==> %s\033[0m\n' "$*"; }
die() { printf 'error: %s\n' "$*" >&2; exit 1; }
need() { [ $# -ge 2 ] && [ -n "$2" ] || die "$1 needs a value"; }

# ask VARIABLE DEFAULT QUESTION: the answers come from the terminal, also
# when the script itself comes through a pipe.
ask() {
    eval "_cur=\$$1"
    [ -z "$_cur" ] || return 0
    _a=""
    if [ $YES = 0 ]; then
        printf '%s [%s]: ' "$3" "$2" > /dev/tty
        IFS= read -r _a < /dev/tty || die "no answer"
    fi
    [ -n "$_a" ] || _a=$2
    eval "$1=\$_a"
}

number() { case "$1" in ""|*[!0-9]*|??????*) return 1 ;; esac; }

check_days() { number "$1" && [ "$1" -ge 1 ] && [ "$1" -le 3650 ] || die "the protection must be 1 to 3650 days, not '$1'"; }
check_port() { number "$1" && [ "$1" -ge 1024 ] && [ "$1" -le 65535 ] || die "the port must be 1024 to 65535, not '$1'"; }

# The name goes into configuration files: plain characters only. Folders
# the service cannot use (its unit hides them) or that belong to the system
# are refused.
check_data() {
    case "$1" in
        "") die "/ cannot be the storage folder" ;;
        /*) ;;
        *) die "the storage folder must start with /" ;;
    esac
    case "$1" in
        *[!A-Za-z0-9._/-]*|*/../*|*/..|*/./*|*/.|*//*) die "the storage folder may hold letters, digits and . _ - / only" ;;
        /|/bin*|/boot*|/dev*|/etc*|/home*|/lib*|/proc*|/root*|/run*|/sbin*|/sys*|/tmp*|/usr*|/var|/var/lib|/var/tmp*|/srv|/mnt|/media|/opt)
            die "$1 cannot be the storage folder; choose one of its own, e.g. /srv/backupzit or /mnt/disk/backupzit" ;;
    esac
    [ ! -L "$1" ] || die "$1 is a link; name the folder itself"
    if [ -e "$1" ]; then
        [ -d "$1" ] || die "$1 is not a folder"
        if [ ! -d "$1/.backupzit" ] && [ -n "$(ls -A "$1" | grep -vx 'lost+found' | head -n 1)" ]; then
            die "$1 is not empty; choose an empty folder"
        fi
    fi
}

# Files are protected with the immutable attribute: try it where the
# storage folder is or will be.
check_immutable() {
    _d=$1
    while [ ! -d "$_d" ]; do _d=$(dirname "$_d"); done
    _fs=$(df -PT "$_d" | awk 'NR == 2 { print $2 }')
    # Newer kernels have the attribute on tmpfs too, which is memory.
    case "$_fs" in
        ext4|ext3|xfs|btrfs) ;;
        *) die "the file system of $_d is $_fs; use ext4, XFS or btrfs on a disk of this server" ;;
    esac
    _t=$(mktemp "$_d/.backupzit-test.XXXXXX") || die "cannot write to $_d"
    if chattr +i "$_t" 2>/dev/null; then
        chattr -i "$_t"
        rm -f "$_t"
    else
        rm -f "$_t"
        die "the immutable attribute cannot be set in $_d ($_fs); a container without that right cannot be a hardened repository"
    fi
}

cleanup() { [ -z "$WORK" ] || rm -rf "$WORK"; }

main() {
    while [ $# -gt 0 ]; do
        case "$1" in
            --lock-days) need "$@"; LOCK_DAYS=$2; shift 2 ;;
            --data) need "$@"; DATA=$2; shift 2 ;;
            --port) need "$@"; PORT=$2; shift 2 ;;
            --key) need "$@"; KEY=$2; shift 2 ;;
            --quota) need "$@"; QUOTA=$2; shift 2 ;;
            --hosts) need "$@"; HOSTS=$2; shift 2 ;;
            --no-auto-updates) AUTO_UPDATES=no; shift ;;
            --disable-ssh) SSH_OFF=yes; shift ;;
            --yes) YES=1; shift ;;
            --version) need "$@"; VERSION=$2; shift 2 ;;
            --source) need "$@"; SOURCE=$2; shift 2 ;;
            -h|--help) echo "Options: --lock-days N --data DIR --port N --key NAME --quota SIZE --hosts LIST --no-auto-updates --disable-ssh --yes --version X --source URL"; exit 0 ;;
            *) die "unknown option $1" ;;
        esac
    done

    [ "$(id -u)" = 0 ] || die "run as root (sudo sh)"
    [ "$(uname -m)" = x86_64 ] || die "BackupZit packages are built for x86_64 (amd64)"
    [ -d /run/systemd/system ] || die "this server does not run systemd"
    [ -r /etc/os-release ] || die "unknown Linux distribution"
    OS_IDS=$(. /etc/os-release; echo "${ID:-} ${ID_LIKE:-}")
    OS_NAME=$(. /etc/os-release; echo "${PRETTY_NAME:-$ID}")
    case " $OS_IDS " in
        *" debian "*|*" ubuntu "*) PM=apt; FORMAT=deb ;;
        *" rhel "*|*" fedora "*|*" centos "*|*" almalinux "*|*" rocky "*) PM=dnf; FORMAT=rpm ;;
        *) die "unsupported distribution $OS_NAME; use Debian, Ubuntu, AlmaLinux or Rocky Linux" ;;
    esac

    # Settings that the removal of an rpm package put aside.
    if [ ! -e /usr/bin/backupzit-repo ] && [ ! -e "$ENV" ] && [ -f "$ENV.rpmsave" ]; then
        cp -p "$ENV.rpmsave" "$ENV"
    fi
    if [ -e "$UNFINISHED" ]; then
        if holds_backups; then
            rm -f "$UNFINISHED" # finished by hand and in use since
        else
            say "An earlier run of this script broke off; setting the repository up again"
            AGAIN=1
        fi
    fi
    INSTALLED=""
    if [ $AGAIN = 1 ]; then
        :
    elif [ -x /usr/bin/backupzit-repo ]; then
        INSTALLED=$(/usr/bin/backupzit-repo version | awk '{ print $2 }')
        [ -n "$INSTALLED" ] || die "the installed backupzit-repo does not tell its version"
        # The package alone, never set up: ask as on a new server.
        if never_set_up; then INSTALLED=""; fi
    elif [ -s "$(config_dir)/keys" ] && [ ! -e "$ENV" ]; then
        # Removed with its settings (apt purge): only the administrator knows
        # where the backups are and how long they were protected.
        [ -n "$DATA" ] && [ -n "$LOCK_DAYS" ] || die "this server has keys of a hardened repository but not its settings any more; name its storage folder and days with --data and --lock-days"
    elif [ -s "$(config_dir)/keys" ]; then
        # The package was removed; its settings and keys are still here.
        INSTALLED=0
    fi
    if [ "$INSTALLED" = 0 ]; then
        say "This server has the settings and keys of a hardened repository: installing the package again, they stay"
    elif [ -n "$INSTALLED" ]; then
        say "BackupZit hardened repository $INSTALLED is installed: updating it, settings and keys stay"
    else
        if [ $YES = 0 ] && ! (: > /dev/tty) 2>/dev/null; then
            die "no terminal to ask on; use --yes with the options you want (see the start of this script)"
        fi
        questions
    fi

    fetch
    if [ -n "$INSTALLED" ]; then
        update_installed
        return
    fi
    install_new
}

# setting NAME: its value in repo.env, without quotes.
setting() { sed -n "s/^$1=//p" "$ENV" 2>/dev/null | tail -n 1 | tr -d "\"'"; }

config_dir() {
    _c=$(setting BACKUPZIT_REPO_CONFIG)
    echo "${_c:-/etc/backupzit-repo}"
}

# A stored file in the folder of its settings.
holds_backups() {
    _s=$(setting BACKUPZIT_REPO_DATA)
    _s=${_s:-/srv/backupzit}
    [ -d "$_s" ] && [ -n "$(ls -A "$_s" | grep -vx -e 'lost+found' -e '\.backupzit' | head -n 1)" ]
}

# Not running, no key and no stored file.
never_set_up() {
    ! systemctl is-active -q backupzit-repo || return 1
    [ ! -s "$(config_dir)/keys" ] || return 1
    ! holds_backups
}

questions() {
    # From options: checked before the first question.
    [ -z "$LOCK_DAYS" ] || check_days "$LOCK_DAYS"
    [ -z "$PORT" ] || check_port "$PORT"
    [ -z "$DATA" ] || check_data "${DATA%/}"

    say "Hardened repository on $(hostname) ($OS_NAME)"
    ask LOCK_DAYS 30 "Days every stored file is protected; nobody can delete it earlier"
    check_days "$LOCK_DAYS"
    if [ -z "$DATA" ] && [ $YES = 0 ]; then
        echo "Disks of this server:"
        df -hPT -x tmpfs -x devtmpfs -x overlay -x squashfs -x efivarfs 2>/dev/null | awk '{ printf "  %-28s %-7s %8s free  %s\n", $1, $2, $5, $7 }' | sed '1d'
        echo "To use another disk, mount it first and name a folder on it. Nothing is formatted here."
    fi
    ask DATA /srv/backupzit "Storage folder"
    DATA=${DATA%/}
    check_data "$DATA"
    ask PORT 8500 "Port of the service"
    check_port "$PORT"
    # Our own service of a run that broke off is stopped before the installation.
    if command -v ss >/dev/null 2>&1 && ss -Hltnp "sport = :$PORT" 2>/dev/null | grep -v '"backupzit-repo"' | grep -q .; then
        die "port $PORT is in use on this server"
    fi
    ask KEY console "Name of the access key for the BackupZit console"
    case "$KEY" in -*|*[!A-Za-z0-9._-]*) die "the name of the key may hold letters, digits and . _ - only" ;; esac
    ask QUOTA none "Most data this key may store, e.g. 500G or 2T, or none"
    [ "$QUOTA" = none ] || printf '%s\n' "$QUOTA" | grep -Eqx '[0-9]{1,6}(\.[0-9]{1,3})?[MGTPmgtp]' || die "write the size like 500G or 2T"
    case "$HOSTS" in *[!A-Za-z0-9.,:_-]*) die "--hosts takes names and addresses with commas between them" ;; esac
    ask AUTO_UPDATES yes "Install security updates of the system automatically (yes/no)"
    ask SSH_OFF no "Switch SSH off when all is done; you then need the server's own screen or VM console (yes/no)"
    AUTO_UPDATES=$(yesno "$AUTO_UPDATES")
    SSH_OFF=$(yesno "$SSH_OFF")
    [ -n "$AUTO_UPDATES" ] && [ -n "$SSH_OFF" ] || die "answer yes or no"
}

yesno() {
    case "$1" in
        y|Y|yes|Yes|YES) echo yes ;;
        n|N|no|No|NO) echo no ;;
    esac
}

# Downloads the release and checks its signature and the package's checksum.
fetch() {
    say "Installing required packages"
    PKGS="openssl ca-certificates e2fsprogs"
    # Some systems have curl-minimal, which does not go together with curl.
    command -v curl >/dev/null 2>&1 || PKGS="$PKGS curl"
    if [ $PM = apt ]; then
        export DEBIAN_FRONTEND=noninteractive
        apt-get update -q
        [ "$AUTO_UPDATES" != yes ] || PKGS="$PKGS unattended-upgrades"
        # shellcheck disable=SC2086
        apt-get install -y -q $PKGS
    else
        [ "$AUTO_UPDATES" != yes ] || PKGS="$PKGS dnf-automatic"
        # shellcheck disable=SC2086
        dnf install -y -q $PKGS
    fi
    openssl version | grep -q '^OpenSSL [3-9]' || die "OpenSSL 3 or newer is needed to check the release signature"
    [ -n "$INSTALLED" ] || check_immutable "$DATA"

    WORK=$(mktemp -d)
    trap cleanup EXIT
    case "$SOURCE" in
        */releases)
            if [ -n "$VERSION" ]; then BASE="$SOURCE/download/v$VERSION"; else BASE="$SOURCE/latest/download"; fi ;;
        *) BASE=$SOURCE ;; # a folder (file:///...) or address with the files of one release
    esac

    say "Downloading the release from $BASE"
    curl -fsSL -o "$WORK/manifest.json" "$BASE/manifest.json" || die "no release found at $BASE"
    curl -fsSL -o "$WORK/manifest.json.sig" "$BASE/manifest.json.sig" || die "the release has no signature"

    # Check the Ed25519 signature with each trusted key (SubjectPublicKeyInfo
    # prefix for Ed25519 + the raw key, both in base64).
    base64 -d "$WORK/manifest.json.sig" > "$WORK/sig.bin" 2>/dev/null || die "invalid release signature"
    OK=0
    for k in $KEYS; do
        printf -- '-----BEGIN PUBLIC KEY-----\nMCowBQYDK2VwAyEA%s\n-----END PUBLIC KEY-----\n' "$k" > "$WORK/key.pem"
        if openssl pkeyutl -verify -pubin -inkey "$WORK/key.pem" -rawin -in "$WORK/manifest.json" -sigfile "$WORK/sig.bin" >/dev/null 2>&1; then
            OK=1
            break
        fi
    done
    [ $OK = 1 ] || die "the release is not signed with a BackupZit release key"

    # The repository package of this distribution's format, with its checksum.
    eval "$(awk -v fmt="$FORMAT" '
        /^[[:space:]]*\{/ { name = kind = format = sum = "" }
        /"version":/ && !ver { ver = $2; gsub(/[",]/, "", ver) }
        /"name":/ { name = $2; gsub(/[",]/, "", name) }
        /"kind":/ { kind = $2; gsub(/[",]/, "", kind) }
        /"format":/ { format = $2; gsub(/[",]/, "", format) }
        /"sha256":/ { sum = $2; gsub(/[",]/, "", sum) }
        /^[[:space:]]*\}/ { if (kind == "repo" && format == fmt) { pkg = name; pkgsum = sum } }
        END { printf "REL_VERSION=%s\nPKG=%s\nPKG_SHA=%s\n", ver, pkg, pkgsum }
    ' "$WORK/manifest.json")"
    case "$PKG" in ""|*/*|*..*) die "the release has no $FORMAT package of the hardened repository" ;; esac
    if [ -n "$INSTALLED" ] && ! older "$INSTALLED" "$REL_VERSION"; then
        return 0
    fi
    say "BackupZit $REL_VERSION: $PKG"
    curl -fsSL -o "$WORK/$PKG" "$BASE/$PKG" || die "download of $PKG failed"
    echo "$PKG_SHA  $WORK/$PKG" | sha256sum -c - >/dev/null || die "checksum of $PKG does not match the signed release"
}

# older A B: version A is older than B.
older() { [ "$1" != "$2" ] && [ "$(printf '%s\n%s\n' "$1" "$2" | sort -V | head -n 1)" = "$1" ]; }

install_package() {
    if [ $PM = apt ]; then
        apt-get install -y -q -o Dpkg::Options::=--force-confold "$WORK/$PKG"
    else
        dnf install -y -q "$WORK/$PKG"
    fi
}

wait_running() {
    for i in $(seq 30); do
        # 401: it answers and asks for a key.
        [ "$(curl -sk --noproxy '*' -o /dev/null -w '%{http_code}' "https://$1/v1/info")" = 401 ] && return 0
        sleep 1
    done
    die "the service did not start; see: journalctl -u backupzit-repo -n 50"
}

update_installed() {
    if ! older "$INSTALLED" "$REL_VERSION"; then
        say "Version $INSTALLED is up to date (the release is $REL_VERSION); nothing was changed"
        return
    fi
    install_package
    [ "$INSTALLED" != 0 ] || systemctl enable --now backupzit-repo >/dev/null 2>&1 || true
    LISTEN=$(setting BACKUPZIT_REPO_LISTEN)
    LISTEN=${LISTEN:-:8500}
    case "$LISTEN" in :*|0.0.0.0:*|"[::]:"*) LISTEN=127.0.0.1:${LISTEN##*:} ;; esac
    wait_running "$LISTEN"
    say "BackupZit hardened repository $REL_VERSION is running; settings, keys and backups are unchanged"
}

install_new() {
    say "Installing BackupZit hardened repository $REL_VERSION"
    # The package creates the certificate: with the names it is reached by.
    IP=$(ip -4 route get 1.1.1.1 2>/dev/null | awk '{for (i = 1; i <= NF; i++) if ($i == "src") print $(i + 1)}')
    [ -n "$HOSTS" ] || HOSTS="${IP:+$IP,}$(hostname -f 2>/dev/null || hostname)"
    BACKUPZIT_REPO_TLS_HOSTS=$HOSTS
    BACKUPZIT_REPO_SCRIPT=1 # no instructions from the package
    export BACKUPZIT_REPO_TLS_HOSTS BACKUPZIT_REPO_SCRIPT
    mkdir -p /etc/backupzit-repo
    : > "$UNFINISHED"
    [ $AGAIN = 0 ] || systemctl stop backupzit-repo 2>/dev/null || true
    install_package

    sed -i "s|^BACKUPZIT_REPO_LOCK_DAYS=.*|BACKUPZIT_REPO_LOCK_DAYS=$LOCK_DAYS|; s|^BACKUPZIT_REPO_DATA=.*|BACKUPZIT_REPO_DATA=$DATA|; s|^BACKUPZIT_REPO_LISTEN=.*|BACKUPZIT_REPO_LISTEN=:$PORT|; s|^#*BACKUPZIT_REPO_TLS_HOSTS=.*|BACKUPZIT_REPO_TLS_HOSTS=$HOSTS|" "$ENV"
    if [ "$DATA" != /srv/backupzit ]; then
        mkdir -p "$DATA"
        chown backupzit-repo:backupzit-repo "$DATA"
        chmod 700 "$DATA"
        # The unit may write below its own folders only; and it starts after
        # the disk is mounted.
        mkdir -p /etc/systemd/system/backupzit-repo.service.d
        printf '[Unit]\nRequiresMountsFor=%s\n\n[Service]\nReadWritePaths=%s\n' "$DATA" "$DATA" > /etc/systemd/system/backupzit-repo.service.d/storage.conf
        systemctl daemon-reload
        su -s /bin/sh backupzit-repo -c "cd '$DATA'" 2>/dev/null || die "the user backupzit-repo cannot reach $DATA: a folder above it is closed for other users"
    else
        # Of a run that broke off and named another folder.
        rm -f /etc/systemd/system/backupzit-repo.service.d/storage.conf
        systemctl daemon-reload
    fi

    if [ "$AUTO_UPDATES" = yes ]; then
        if [ $PM = apt ]; then
            printf 'APT::Periodic::Update-Package-Lists "1";\nAPT::Periodic::Unattended-Upgrade "1";\n' > /etc/apt/apt.conf.d/20auto-upgrades
        else
            sed -i 's/^upgrade_type.*/upgrade_type = security/; s/^apply_updates.*/apply_updates = yes/' /etc/dnf/automatic.conf 2>/dev/null || true
            systemctl enable --now dnf-automatic.timer >/dev/null 2>&1 || true
        fi
    fi
    if command -v firewall-cmd >/dev/null 2>&1 && firewall-cmd --state >/dev/null 2>&1; then
        firewall-cmd -q --permanent --add-port="$PORT/tcp" && firewall-cmd -q --reload
    elif command -v ufw >/dev/null 2>&1 && ufw status 2>/dev/null | grep -q 'Status: active'; then
        ufw allow "$PORT/tcp" >/dev/null
    fi

    systemctl enable backupzit-repo >/dev/null 2>&1 || true
    systemctl restart backupzit-repo
    wait_running "127.0.0.1:$PORT"

    echo
    say "The hardened repository $REL_VERSION is running; every file is protected for $LOCK_DAYS days"
    # The key goes from the program straight to the screen: not into a
    # variable, a file or a command line.
    # Of a run that broke off: nobody may have seen it.
    if [ $AGAIN = 1 ] && [ -s /etc/backupzit-repo/keys ]; then /usr/bin/backupzit-repo remove-key "$KEY" >/dev/null 2>&1 || true; fi
    if /usr/bin/backupzit-repo keys 2>/dev/null | awk '{ print $1 }' | grep -Fqx -e "$KEY"; then
        echo "The access key $KEY of the earlier installation still works."
        /usr/bin/backupzit-repo fingerprint
    elif [ "$QUOTA" = none ]; then
        /usr/bin/backupzit-repo add-key "$KEY"
    else
        /usr/bin/backupzit-repo add-key "$KEY" --quota "$QUOTA"
    fi
    rm -f "$UNFINISHED"
    echo
    echo "In the BackupZit console: Storage targets -> Add target -> Hardened repository"
    echo "  Server:       ${IP:-<address of this server>}:$PORT"
    echo "  Folder:       a name of your choice, e.g. backups"
    echo "  Access key and certificate fingerprint: as shown above. Copy the key now, it is not shown again."
    echo "Update later on this server with: sudo backupzit-repo update"
    if [ "$SSH_OFF" = yes ]; then
        for u in ssh.socket sshd.socket ssh.service sshd.service; do
            systemctl disable --now "$u" >/dev/null 2>&1 || true
        done
        echo "SSH is switched off. Your present connection may stay open until you close it."
    else
        echo "Recommended: switch SSH off when the storage target works (systemctl disable --now ssh, or sshd)."
    fi
}

# The whole script is read before anything runs: a download that breaks off
# does nothing.
main "$@"

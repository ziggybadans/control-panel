#!/usr/bin/env bash
# claude-user.sh: sets up a locked-down, read-only "claude" account on the
# server for Claude Code sessions, checks it, or removes it again.
#
#   sudo bash claude-user.sh install <public-key-file>
#   sudo bash claude-user.sh test                  # runs the checks; changes nothing
#   sudo bash claude-user.sh uninstall [--purge]   # --purge also deletes Claude's home
#
# What the account gets:
#   - SSH login with one key, only from the LAN or the tailnet
#   - a chroot (/srv/claude/jail). It sees read-only /usr and /etc, a
#     read-only view of /media/pool, and its home. Nothing else on the system.
#   - in /media/pool/users, only the folders named in KEEP_VISIBLE. Everyone
#     else's folders, including ones added later, are left out.
#   - a 16G home (a disk image), the only place it can write, so it can't fill
#     the system disk
#   - no network, no sudo or setuid programs, no port forwarding, no way to
#     change its own SSH keys, no systemd user manager (that would run outside
#     the chroot), and a capped share of CPU, memory and swap
#
# How it's built: claude-jail.service runs this script (installed as
# /usr/local/sbin/claude-jail) with "up" at boot and "down" at shutdown.
# Everything lives under /srv/claude, which only root can enter, and nothing
# mounted there propagates back out. The pool view starts as an empty tmpfs;
# only the allowed parts of the pool are bound into it, one by one, so losing
# any mount shows an empty folder rather than something hidden. The finished
# view goes into the jail last; if any step fails, the jail stays empty.
# /etc/fstab isn't touched. New folders at the top of the pool (or in a folder
# with hidden parts) appear after `systemctl restart claude-jail`.
#
# install asks before changing anything and switches login on only after
# every check passes. Settings for install, as environment variables
# (sudo VAR=value bash claude-user.sh install ...):
#   HOME_SIZE=16G           size of Claude's home
#   KEEP_VISIBLE="ziggy"    folders in /media/pool/users it may see
#                           (space-separated, any letter case)
#   EXTRA_HIDE=""           other pool folders to leave out, colon-separated
#   FROM_NETS=...           where the key may log in from (default: LAN and tailnet)
#   CLAUDE_UID=""           uid for the account (default: picks a free one)

set -euo pipefail
umask 022
export LC_ALL=C

ACCOUNT=claude
GECOS="Claude Code (read-only, chrooted)"
BASE=/srv/claude
JAIL=$BASE/jail
STAGE=$BASE/stage
VIEW_SRC=$STAGE/all # bindfs view of the whole pool (never shown to Claude)
SKEL=$STAGE/pool    # tmpfs skeleton holding only the allowed parts
IMG=$BASE/home.img
JHOME=$JAIL/home/$ACCOUNT
POOL=/media/pool
USERS_DIR=$POOL/users
CONF=/etc/claude-jail.conf
SELF=/usr/local/sbin/claude-jail
UNIT_DIR=/etc/systemd/system
JAIL_UNIT=claude-jail.service
NET_UNIT=claude-jail-net.service
KEY_DIR=/etc/ssh/authorized_keys
KEY_FILE=$KEY_DIR/$ACCOUNT
SSHD=/usr/sbin/sshd
SSHD_DROPIN=/etc/ssh/sshd_config.d/60-claude-jail.conf
NFT_FILE=/etc/claude-jail.nft
NFT_TABLE="inet claude_jail"
SLICE_CONF=50-claude-jail.conf
PROBE_NAME=.claude-write-probe
MAX_BINDS=2000

HOME_SIZE=${HOME_SIZE:-16G}
KEEP_VISIBLE=${KEEP_VISIBLE:-ziggy}
EXTRA_HIDE=${EXTRA_HIDE:-}
FROM_NETS=${FROM_NETS:-192.168.8.0/24,100.64.0.0/10,fd7a:115c:a1e0::/48}
CLAUDE_UID=${CLAUDE_UID:-}

APPLYING=no
BRINGING_UP=no
FAILS=0
BINDS=0
VIEW_DEV=""
WANTED=()
EXTRAS=()
EXTRAS_REL=()
NFT_BIN=$(command -v nft 2>/dev/null || true)
CHROOT=$(command -v chroot 2>/dev/null || true)

# --- helpers ------------------------------------------------------------------

say() { printf '%s\n' "$*"; }
step() { printf '\n-> %s\n' "$*"; }
warn() { printf 'warning: %s\n' "$*" >&2; }
die() {
	printf '\nerror: %s\n' "$*" >&2
	exit 1
}

on_exit() {
	local rc=$?
	if [ "$rc" -ne 0 ] && [ "$BRINGING_UP" = yes ]; then
		teardown keep-base >/dev/null 2>&1 || true
		printf 'Took the jail back down, so Claude sees nothing until this is fixed.\n' >&2
	fi
	if [ "$rc" -ne 0 ] && [ "$APPLYING" = yes ]; then
		printf '\nInstall stopped partway. SSH login for %s has NOT been switched on.\n' "$ACCOUNT" >&2
		printf 'To undo what was done:  sudo bash %s uninstall\n' "$0" >&2
	fi
}
trap on_exit EXIT

require_root() { [ "$(id -u)" -eq 0 ] || die "run this as root: sudo bash $0 ..."; }

confirm() {
	[ -t 0 ] || die "this asks for confirmation, so run it interactively (ssh -t ...)"
	local reply
	printf '\n%s Type yes to continue: ' "$1"
	read -r reply
	if [ "$reply" != yes ]; then
		say "Cancelled. Nothing was changed."
		exit 1
	fi
}

need_cmds() {
	local c missing=()
	for c in "$@"; do
		command -v "$c" >/dev/null 2>&1 || missing+=("$c")
	done
	[ ${#missing[@]} -eq 0 ] || die "missing commands: ${missing[*]}"
}

q() { printf '%q' "$1"; }
has_opt() {
	case ",$1," in *",$2,"*) return 0 ;; esac
	return 1
}
mount_opts() { findmnt -rn -o OPTIONS --mountpoint "$1" 2>/dev/null | tail -n1 || true; }
fstype_at() { findmnt -rn -o FSTYPE --mountpoint "$1" 2>/dev/null | tail -n1 || true; }
propagation_at() { findmnt -rn -o PROPAGATION --mountpoint "$1" 2>/dev/null | tail -n1 || true; }
# findmnt shows an unbindable mount as "private,unbindable" (a private one as
# just "private", a shared one as "shared", with ",slave" for slaves).
is_unbindable() {
	case $(propagation_at "$1") in unbindable | private,unbindable) return 0 ;; esac
	return 1
}

# True if $1 is a directory whose path contains no symlinks at all.
plain_dir() { [ -d "$1" ] && [ ! -L "$1" ] && [ "$(realpath -e -- "$1" 2>/dev/null)" = "$1" ]; }

# Every mount at or under BASE, deepest first.
our_mounts() {
	local m
	awk '{print $5}' /proc/self/mountinfo | while IFS= read -r m; do
		m=$(printf '%b' "$m") # mountinfo escapes spaces as \040
		case $m in "$BASE" | "$BASE"/*) printf '%d %s\n' "${#m}" "$m" ;; esac
	done | sort -rn | cut -d' ' -f2-
}
our_mounts_but_base() { our_mounts | grep -vxF -- "$BASE" || true; }

# "maj:min<TAB>root" of the topmost mount at mount point $1, from mountinfo.
mount_info() {
	local id parent dev root mp rest want=$1 out=""
	while read -r id parent dev root mp rest; do
		printf -v mp '%b' "$mp"
		if [ "$mp" = "$want" ]; then
			printf -v root '%b' "$root"
			out="$dev"$'\t'"$root"
		fi
	done </proc/self/mountinfo
	printf '%s\n' "$out"
}

net_block_loaded() {
	local out
	out=$("$NFT_BIN" list table $NFT_TABLE 2>/dev/null || true)
	grep -Eq "skuid (\"?$ACCOUNT\"?|$(id -u "$ACCOUNT")) " <<<"$out"
}

sshd_effective() { "$SSHD" -T -C "user=$1,host=localhost,addr=127.0.0.1"; }

reload_ssh() {
	if systemctl is-active --quiet ssh.service; then
		systemctl reload ssh.service
	elif systemctl is-active --quiet ssh.socket; then
		: # socket-activated sshd reads the config afresh for every connection
	else
		warn "no running ssh service found; reload sshd yourself to apply the change"
	fi
}

# Runs a command as the account inside the jail, the way an SSH login would.
as_claude() {
	env -i HOME="/home/$ACCOUNT" USER="$ACCOUNT" LOGNAME="$ACCOUNT" SHELL=/bin/bash \
		PATH=/usr/local/bin:/usr/bin:/bin LANG=C.UTF-8 \
		"$CHROOT" --userspec="$ACCOUNT:$ACCOUNT" -- "$JAIL" /bin/bash -c "$1" </dev/null
}

pass() { printf '   ok    %s\n' "$*"; }
fail() {
	printf '   FAIL  %s\n' "$*"
	FAILS=$((FAILS + 1))
}

# --- settings -----------------------------------------------------------------

load_conf() {
	local owner mode line key val
	[ -f "$CONF" ] || die "$CONF is missing (is the account installed?)"
	read -r owner mode < <(stat -c '%u %a' -- "$CONF")
	if [ "$owner" -ne 0 ] || [ $((8#$mode & 8#022)) -ne 0 ]; then
		die "$CONF must be owned by root and not writable by others"
	fi
	while IFS= read -r line; do
		case $line in
		ACCOUNT_UID=* | KEEP_VISIBLE=* | EXTRA_HIDE=*)
			key=${line%%=*}
			val=${line#*=}
			val=${val#\"}
			val=${val%\"}
			printf -v "$key" '%s' "$val"
			;;
		esac
	done <"$CONF"
}

write_conf() {
	cat >"$CONF" <<EOF
# Managed by claude-user.sh: settings claude-jail.service uses at every start.
# To change them, run uninstall and then install again.
ACCOUNT_UID=$ACCOUNT_UID
KEEP_VISIBLE="$KEEP_VISIBLE"
EXTRA_HIDE="$EXTRA_HIDE"
EOF
	chmod 0644 -- "$CONF"
}

parse_settings() {
	local p e raw=()
	case $KEEP_VISIBLE$EXTRA_HIDE in *'"'* | *$'\n'* | *\\*) die "KEEP_VISIBLE and EXTRA_HIDE can't contain quotes, backslashes or line breaks" ;; esac
	read -r -a WANTED <<<"$KEEP_VISIBLE"
	for p in "${WANTED[@]}"; do
		case $p in */* | . | ..) die "KEEP_VISIBLE takes folder names, not paths: $p" ;; esac
	done
	EXTRAS=() EXTRAS_REL=()
	[ -n "$EXTRA_HIDE" ] || return 0
	IFS=: read -r -a raw <<<"$EXTRA_HIDE"
	for p in "${raw[@]}"; do
		[ -n "$p" ] || continue
		p=${p%/}
		case $p in
		*/../* | */.. | */./* | */.) die "EXTRA_HIDE can't contain '.' or '..': $p" ;;
		"$USERS_DIR" | "$USERS_DIR"/*) die "EXTRA_HIDE can't point into $USERS_DIR (left out there already unless kept): $p" ;;
		"$POOL"/?*) ;;
		*) die "EXTRA_HIDE entries must be inside $POOL: $p" ;;
		esac
		for e in "${EXTRAS[@]}"; do
			case $p in "$e" | "$e"/*) die "EXTRA_HIDE has nested or repeated entries: $e and $p" ;; esac
			case $e in "$p"/*) die "EXTRA_HIDE has nested entries: $p and $e" ;; esac
		done
		EXTRAS+=("$p")
		EXTRAS_REL+=("${p#"$POOL"/}")
	done
}

# NUL-separated names of the folders in USERS_DIR that stay visible: real
# directories (never symlinks) whose names are in KEEP_VISIBLE, any case.
kept_users() {
	local name k
	plain_dir "$USERS_DIR" || return 0
	while IFS= read -r -d '' name; do
		for k in "${WANTED[@]}"; do
			if [ "${name,,}" = "${k,,}" ]; then
				printf '%s\0' "$name"
				break
			fi
		done
	done < <(find "$USERS_DIR" -mindepth 1 -maxdepth 1 -type d -printf '%f\0')
}

# Everything else in USERS_DIR, one per line (for display).
hidden_users() {
	local kept name
	[ -d "$USERS_DIR" ] || return 0
	kept=$(kept_users | tr '\0' '\n')
	find "$USERS_DIR" -mindepth 1 -maxdepth 1 -printf '%f\n' | sort | while IFS= read -r name; do
		grep -qxF -- "$name" <<<"$kept" || printf '%s\n' "$name"
	done
}

# --- the jail itself: up / down (run by claude-jail.service) ------------------

end_sessions() {
	local uid pid
	getent passwd "$ACCOUNT" >/dev/null || return 0
	uid=$(id -u "$ACCOUNT")
	loginctl terminate-user "$ACCOUNT" >/dev/null 2>&1 || true
	# Kill what's left only if it runs inside the jail: other processes that
	# happen to share the uid (a container's, say) are left alone.
	for pid in $(pgrep -u "$uid" 2>/dev/null || true); do
		if [ "$(readlink "/proc/$pid/root" 2>/dev/null || true)" = "$JAIL" ]; then
			kill -KILL "$pid" 2>/dev/null || true
		fi
	done
	sleep 1
}

teardown() {
	local keep=${1:-} m
	# The pool view goes first, each copy as a whole tree, so nothing inside it
	# has to be looked up on the way out.
	for m in "$JAIL$POOL" "$SKEL"; do
		if mountpoint -q -- "$m"; then
			umount -R -- "$m" 2>/dev/null || umount -l -- "$m" || warn "couldn't unmount $m"
		fi
	done
	while IFS= read -r m; do
		[ -n "$m" ] || continue
		if [ "$keep" = keep-base ] && [ "$m" = "$BASE" ]; then continue; fi
		umount -- "$m" 2>/dev/null || umount -l -- "$m" || warn "couldn't unmount $m"
	done < <(our_mounts)
}

ro_bind() { # source target [extra options]
	mount --bind -- "$1" "$2"
	mount --make-private -- "$2"
	mount -o "remount,bind,ro,nosuid,nodev${3:+,$3}" -- "$2"
}

# Is this pool entry (path relative to the pool) left out of the view?
is_hidden() {
	local path=$1 src=$2 e k name
	for e in "${EXTRAS_REL[@]}"; do
		if [ "$path" = "$e" ]; then return 0; fi
	done
	case $path in
	users/*)
		# In users only the kept folders show, and only as real folders.
		if [ ! -d "$src" ] || [ -L "$src" ]; then return 0; fi
		name=${path#users/}
		for k in "${WANTED[@]}"; do
			if [ "${name,,}" = "${k,,}" ]; then return 1; fi
		done
		return 0
		;;
	esac
	return 1
}

# Does this entry hold hidden things, so it has to be rebuilt piece by piece?
needs_level() {
	local path=$1 e
	if [ "$path" = users ]; then return 0; fi
	for e in "${EXTRAS_REL[@]}"; do
		case $e in "$path"/*) return 0 ;; esac
	done
	return 1
}

# Binds one entry of the bindfs view into the skeleton, then checks it really
# came from the view: had the entry been swapped for a symlink a moment ago,
# the bind would point somewhere else on the host.
bind_view() {
	local path=$1 src=$VIEW_SRC/$1 dst=$SKEL/$1 info
	BINDS=$((BINDS + 1))
	[ "$BINDS" -le "$MAX_BINDS" ] || die "more than $MAX_BINDS entries to bind; the pool layout needs a closer look"
	mount --bind -- "$src" "$dst"
	info=$(mount_info "$dst")
	[ "$info" = "$VIEW_DEV"$'\t'"/$path" ] || die "binding $path landed somewhere unexpected ($info)"
	mount -o remount,bind,ro,nosuid,nodev,noexec -- "$dst"
}

# Fills one folder of the skeleton ("" is the pool itself).
populate() {
	local rel=$1 src dst name path target
	src=$VIEW_SRC${rel:+/$rel}
	dst=$SKEL${rel:+/$rel}
	while IFS= read -r -d '' name; do
		case $name in *$'\n'* | *\\*) continue ;; esac # can't be tracked safely: left out
		path=${rel:+$rel/}$name
		if is_hidden "$path" "$src/$name"; then continue; fi
		if needs_level "$path"; then
			if [ ! -d "$src/$name" ] || [ -L "$src/$name" ]; then continue; fi
			mkdir -m 0755 -- "$dst/$name"
			populate "$path"
		elif [ -L "$src/$name" ]; then
			# Recreated as a symlink: inside the chroot it resolves within the jail.
			target=$(readlink -- "$src/$name") || continue
			ln -s -- "$target" "$dst/$name"
		elif [ -d "$src/$name" ]; then
			mkdir -m 0755 -- "$dst/$name"
			bind_view "$path"
		elif [ -f "$src/$name" ]; then
			: >"$dst/$name"
			bind_view "$path"
		fi # sockets, pipes and devices are left out
	done < <(find "$src" -mindepth 1 -maxdepth 1 -printf '%f\0')
}

do_up() {
	local i d
	require_root
	need_cmds bindfs mount umount findmnt mountpoint realpath find readlink loginctl pgrep seq
	[ -n "$NFT_BIN" ] || die "nft is missing"
	load_conf
	parse_settings

	for i in $(seq 1 120); do
		if mountpoint -q -- "$POOL"; then break; fi
		sleep 1
	done
	mountpoint -q -- "$POOL" || die "$POOL isn't mounted"
	plain_dir "$POOL" || die "$POOL has a symlink in its path"
	[ -d "$JAIL/usr" ] && [ -d "$VIEW_SRC" ] && [ -d "$SKEL" ] && [ -f "$IMG" ] || die "the jail isn't set up; run install"
	net_block_loaded || die "the network block isn't loaded ($NET_UNIT), so not starting without it"

	end_sessions
	teardown keep-base
	[ -z "$(our_mounts_but_base)" ] || die "old jail mounts are still there: $(our_mounts_but_base | tr '\n' ' ')"
	BRINGING_UP=yes

	# BASE is made unbindable once per boot: nothing mounted under it
	# propagates out, and others' recursive binds of / leave it out.
	if ! mountpoint -q -- "$BASE"; then
		mount --bind -- "$BASE" "$BASE"
		mount --make-private -- "$BASE"
		mount --make-unbindable -- "$BASE"
		mount -o remount,bind,nosuid -- "$BASE"
	fi
	is_unbindable "$BASE" || die "$BASE should be an unbindable mount (findmnt says: $(propagation_at "$BASE")); a reboot sorts this out"

	ro_bind /usr "$JAIL/usr"
	for d in bin sbin lib lib32 lib64 libx32; do
		if [ -d "/$d" ] && [ ! -L "/$d" ]; then ro_bind "/$d" "$JAIL/$d"; fi
	done
	ro_bind /etc "$JAIL/etc" noexec
	mount -t proc -o nosuid,nodev,noexec,hidepid=2 -- proc "$JAIL/proc"
	mount -o loop,nosuid,nodev -- "$IMG" "$JHOME"

	# The pool view: bindfs makes it read-only with every file readable; the
	# skeleton then takes only the allowed parts of it.
	bindfs -o ro,perms=a+rD,allow_other,nosuid,nodev,noexec "$POOL" "$VIEW_SRC"
	VIEW_DEV=$(mount_info "$VIEW_SRC" | cut -f1)
	[ -n "$VIEW_DEV" ] || die "couldn't find the bindfs mount"
	mount -t tmpfs -o mode=0755,size=1m,nosuid,nodev,noexec -- claude-view "$SKEL"
	BINDS=0
	populate ""
	mount -o remount,ro -- "$SKEL"

	# Only now does the view go into the jail.
	mount --rbind -- "$SKEL" "$JAIL$POOL"
	mount --make-rprivate -- "$JAIL$POOL"
	mount -o remount,bind,ro,nosuid,nodev,noexec -- "$JAIL$POOL"
	[ "$(fstype_at "$JAIL$POOL")" = tmpfs ] || die "the pool view didn't make it into the jail"

	BRINGING_UP=no
	say "claude jail is up ($BINDS parts of the pool shown)"
}

do_down() {
	require_root
	end_sessions
	teardown keep-base
	[ -z "$(our_mounts_but_base)" ] || die "some jail mounts are still there: $(our_mounts_but_base | tr '\n' ' ')"
	say "claude jail is down"
}

# --- install ------------------------------------------------------------------

pick_uid() {
	local u used
	used=$(ps -e -o uid= | tr -d ' ' | sort -u)
	if [ -n "$CLAUDE_UID" ]; then
		[[ $CLAUDE_UID =~ ^[0-9]+$ ]] || die "CLAUDE_UID must be a number"
		set -- "$CLAUDE_UID"
	else
		set -- $(seq 899 -1 200)
	fi
	for u in "$@"; do
		if getent passwd "$u" >/dev/null || getent group "$u" >/dev/null || grep -qx -- "$u" <<<"$used"; then
			continue
		fi
		printf '%s\n' "$u"
		return 0
	done
	return 1
}

preflight_install() {
	local pubkey=$1 p e owner mode bytes need avail sim

	need_cmds awk sed grep find findmnt mountpoint mount umount mkfs.ext4 fallocate numfmt \
		chroot useradd usermod userdel mknod ssh-keygen systemctl loginctl pgrep ps unshare \
		timeout apt-get mktemp realpath readlink runuser seq stat paste
	[ -n "$NFT_BIN" ] ||
		die "nft isn't installed. Install it with 'apt install nftables', but don't enable nftables.service: its default config flushes UFW's rules."
	[ -x "$SSHD" ] || die "$SSHD not found"
	[ -f "$0" ] || die "run the script from a file (sudo bash claude-user.sh ...), not a pipe"

	if getent passwd "$ACCOUNT" >/dev/null || getent group "$ACCOUNT" >/dev/null; then
		die "a user or group named $ACCOUNT already exists. If it's from an earlier install, run 'uninstall' first."
	fi
	if [ -n "$(our_mounts)" ] || [ -e "$KEY_FILE" ] || [ -e "$SSHD_DROPIN" ] || [ -e "$CONF" ] ||
		[ -e "$UNIT_DIR/$JAIL_UNIT" ] || [ -e "$UNIT_DIR/$NET_UNIT" ]; then
		die "partly installed already. Run 'uninstall' first; Claude's home is kept unless you add --purge."
	fi

	[[ $FROM_NETS =~ ^[0-9a-fA-F:./,]+$ ]] || die "FROM_NETS should be a comma-separated list of networks: $FROM_NETS"
	bytes=$(numfmt --from=iec -- "$HOME_SIZE" 2>/dev/null) || die "HOME_SIZE should be a size like 16G: $HOME_SIZE"
	[ "$bytes" -ge $((1024 * 1024 * 1024)) ] || die "HOME_SIZE should be at least 1G"

	[ -f "$pubkey" ] || die "public key file not found: $pubkey"
	KEY_LINE=$(grep -v -e '^[[:space:]]*#' -e '^[[:space:]]*$' -- "$pubkey" || true)
	[ -n "$KEY_LINE" ] && [ "$(printf '%s\n' "$KEY_LINE" | wc -l)" -eq 1 ] ||
		die "$pubkey should contain exactly one public key"
	case $KEY_LINE in
	ssh-ed25519\ * | ssh-rsa\ * | ecdsa-sha2-*\ * | sk-*\ *) ;;
	*) die "$pubkey doesn't look like a plain public key line" ;;
	esac
	KEY_FP=$(ssh-keygen -l -f "$pubkey") || die "ssh-keygen can't read $pubkey"

	mountpoint -q -- "$POOL" || die "$POOL isn't mounted"
	plain_dir "$POOL" || die "$POOL has a symlink in its path"
	parse_settings
	for e in "${EXTRAS[@]}"; do
		[ -e "$e" ] || [ -L "$e" ] || die "EXTRA_HIDE entry doesn't exist (typo?): $e"
	done

	# sshd refuses a chroot unless every path component is root-owned and not
	# writable by group or others.
	for p in / /srv "$BASE" "$JAIL"; do
		[ -e "$p" ] || [ -L "$p" ] || continue
		[ -d "$p" ] && [ ! -L "$p" ] || die "$p should be a plain directory"
		read -r owner mode < <(stat -c '%u %a' -- "$p")
		if [ "$owner" -ne 0 ] || [ $((8#$mode & 8#022)) -ne 0 ]; then
			die "$p must be owned by root and not group/world-writable for the chroot to work"
		fi
	done
	if has_opt "$(findmnt -rn -o OPTIONS --target /srv | tail -n1)" nodev; then
		die "/srv is on a filesystem mounted nodev, so the jail's /dev/null can't work there"
	fi

	if [ -e "$IMG" ]; then
		NEW_IMG=no
	else
		NEW_IMG=yes
		need=$((bytes + 5 * 1024 * 1024 * 1024))
		avail=$(df -B1 --output=avail /srv | tail -n1 | tr -d ' ')
		[ "$avail" -ge "$need" ] || die "not enough free space on /srv for a $HOME_SIZE home plus 5G headroom"
	fi

	"$SSHD" -t || die "the current sshd config fails 'sshd -t'; not touching it"
	grep -Eq '^[[:space:]]*Include[[:space:]]+/etc/ssh/sshd_config\.d/\*\.conf' /etc/ssh/sshd_config ||
		die "/etc/ssh/sshd_config doesn't include /etc/ssh/sshd_config.d/*.conf"

	PKGS=() PKG_PLAN=""
	command -v bindfs >/dev/null 2>&1 || PKGS+=(bindfs)
	if [ ${#PKGS[@]} -gt 0 ]; then
		sim=$(apt-get -s install --no-install-recommends "${PKGS[@]}" 2>&1) ||
			die "apt can't install ${PKGS[*]} (try 'sudo apt update' first):
$sim"
		if grep -q '^Remv' <<<"$sim"; then
			die "installing ${PKGS[*]} would remove other packages, so stopping:
$(grep '^Remv' <<<"$sim")"
		fi
		PKG_PLAN=$(grep '^Inst' <<<"$sim" | awk '{print $2}' | tr '\n' ' ' || true)
	fi

	ACCOUNT_UID=$(pick_uid) || die "couldn't find a free uid${CLAUDE_UID:+ ($CLAUDE_UID is taken or in use)}"
	HOSTNET=""
	if command -v docker >/dev/null 2>&1; then
		HOSTNET=$(timeout 10 docker ps --filter network=host --format '{{.Names}}' 2>/dev/null | tr '\n' ' ' || true)
	fi

	REF_USER=${SUDO_USER:-root}
	if [ "$REF_USER" = "$ACCOUNT" ]; then REF_USER=root; fi
}

print_install_summary() {
	local kept hidden
	kept=$(kept_users | tr '\0' '\n' | paste -sd, - | sed 's/,/, /g')
	hidden=$(hidden_users | paste -sd, - | sed 's/,/, /g')
	say ""
	say "This sets up a locked-down, read-only account for Claude Code sessions:"
	say ""
	say "  account   $ACCOUNT, uid $ACCOUNT_UID: no password, no sudo, no other groups,"
	say "            no systemd user manager"
	say "  login     SSH with this key only, from $FROM_NETS"
	say "            $KEY_FP"
	say "  jail      $JAIL (chroot). It sees read-only /usr and /etc, a read-only"
	say "            view of $POOL, and its home. Nothing else."
	if [ -e "$USERS_DIR" ] || [ -L "$USERS_DIR" ]; then
		if plain_dir "$USERS_DIR"; then
			say "  users     in $USERS_DIR it sees only: ${kept:-(nothing)}"
			say "            left out: ${hidden:-(nothing else there yet)}, and anything added later"
		else
			say "  users     $USERS_DIR isn't a plain folder, so it's left out entirely"
		fi
	fi
	if [ ${#EXTRAS[@]} -gt 0 ]; then say "  left out  also: ${EXTRAS[*]}"; fi
	if [ "$NEW_IMG" = yes ]; then
		say "  home      $IMG, a new $HOME_SIZE disk image: the only place it can write"
	else
		say "  home      $IMG (already exists, kept as is)"
	fi
	say "  network   none for its own processes (nftables); its SSH session still works"
	say "  limits    CPU and disk I/O weight 20 (default is 100), memory 15%, no swap,"
	say "            512 processes"
	if [ ${#PKGS[@]} -gt 0 ]; then say "  packages  apt installs: $PKG_PLAN"; fi
	say ""
	say "New files: $SELF, $CONF, $NFT_FILE,"
	say "  $UNIT_DIR/{$JAIL_UNIT,$NET_UNIT}, a mask for user@$ACCOUNT_UID.service,"
	say "  a resource-limit drop-in for its user slice, $SSHD_DROPIN and $KEY_FILE."
	say "  /etc/fstab isn't touched, and nothing on the pool is changed."
	say "Before login is switched on, the script checks that sshd's settings for"
	say "$REF_USER and root come out identical."
	if [ -n "$HOSTNET" ]; then
		say ""
		warn "containers on the host network: $HOSTNET"
		warn "the network block matches uid $ACCOUNT_UID; one of those would lose network if it ran as that uid"
	fi
}

make_dev() {
	local p=$JAIL/dev/$1
	[ -c "$p" ] || mknod -m 0666 "$p" c "$2" "$3"
}

build_skeleton() {
	local d
	install -d -m 0700 -o root -g root -- "$BASE" "$STAGE"
	install -d -m 0755 -o root -g root -- "$JAIL" "$JAIL/usr" "$JAIL/etc" "$JAIL/proc" \
		"$JAIL/dev" "$JAIL/home" "$JHOME" "$JAIL/media" "$JAIL$POOL" "$VIEW_SRC" "$SKEL"
	for d in bin sbin lib lib32 lib64 libx32; do
		if [ -L "/$d" ]; then
			ln -sfn -- "$(readlink "/$d")" "$JAIL/$d"
		elif [ -d "/$d" ]; then
			install -d -m 0755 -o root -g root -- "$JAIL/$d"
		fi
	done
	make_dev null 1 3
	make_dev zero 1 5
	make_dev full 1 7
	make_dev random 1 8
	make_dev urandom 1 9
	make_dev tty 5 0
	ln -sfn /proc/self/fd "$JAIL/dev/fd"
	ln -sfn /proc/self/fd/0 "$JAIL/dev/stdin"
	ln -sfn /proc/self/fd/1 "$JAIL/dev/stdout"
	ln -sfn /proc/self/fd/2 "$JAIL/dev/stderr"
	ln -sfn "home/$ACCOUNT/.tmp" "$JAIL/tmp"
}

create_home_image() {
	rm -f -- "$IMG.tmp"
	install -m 0600 /dev/null "$IMG.tmp"
	fallocate -l "$HOME_SIZE" "$IMG.tmp"
	mkfs.ext4 -q -F -L claude-home -m 0 "$IMG.tmp"
	mv -f -- "$IMG.tmp" "$IMG"
}

setup_home() {
	local p tmp
	mountpoint -q -- "$JHOME" || die "$JHOME isn't mounted"
	# chown -R changes symlinks themselves, never what they point to.
	chown -R -- "$ACCOUNT:$ACCOUNT" "$JHOME"
	chmod 0700 -- "$JHOME"
	# A kept home could hold symlinks left by an old account; never follow them as root.
	for p in .tmp README; do
		[ ! -L "$JHOME/$p" ] || die "$JHOME/$p is a symlink; not touching it"
	done
	[ -d "$JHOME/.tmp" ] || install -d -m 0700 -o "$ACCOUNT" -g "$ACCOUNT" -- "$JHOME/.tmp"
	tmp=$(mktemp -- "$JHOME/.readme.XXXXXX")
	cat >"$tmp" <<EOF
This is the claude account on this server, set up by deploy/claude-user.sh
in the control-panel repo. It is read-only by design.

- You're in a chroot. Only /usr and /etc (read-only), /media/pool and this
  home exist. Paths under /media/pool match the real paths on the server.
- /media/pool is a read-only view of the real pool: every file can be read,
  nothing can be changed. In /media/pool/users only some folders are shown;
  the rest are other people's and left out on purpose. New folders at the top
  of the pool show up when the jail is restarted.
- You can only write in /home/claude, a $HOME_SIZE disk. /tmp points here too.
- There's no network access and no sudo.
EOF
	chown -- "$ACCOUNT:$ACCOUNT" "$tmp"
	chmod 0644 -- "$tmp"
	mv -fT -- "$tmp" "$JHOME/README"
}

setup_limits() {
	local dir=$UNIT_DIR/user-$ACCOUNT_UID.slice.d
	# systemd --user would run as the account outside the chroot, and its
	# /proc/<pid>/root would lead straight out of the jail.
	systemctl mask "user@$ACCOUNT_UID.service"
	install -d -m 0755 -- "$dir"
	cat >"$dir/$SLICE_CONF" <<EOF
# Managed by claude-user.sh: keeps Claude's sessions from starving the server.
[Slice]
CPUWeight=20
IOWeight=20
MemoryMax=15%
MemorySwapMax=0
TasksMax=512
EOF
	systemctl daemon-reload
}

setup_network_block() {
	cat >"$NFT_FILE" <<EOF
# Managed by claude-user.sh: processes of the $ACCOUNT account get no network.
# Its SSH session isn't affected: that socket was opened by sshd, not by $ACCOUNT.
# Self-contained table; never "flush ruleset" here, that would wipe UFW's rules.
table $NFT_TABLE
delete table $NFT_TABLE
table $NFT_TABLE {
	chain output {
		type filter hook output priority filter; policy accept;
		meta skuid $ACCOUNT_UID counter reject
	}
}
EOF
	"$NFT_BIN" -c -f "$NFT_FILE" || die "nft rejected $NFT_FILE"
	# No ExecStop: stopping the unit must not lift the block. PartOf puts the
	# table back if nftables.service restarts and flushes everything.
	cat >"$UNIT_DIR/$NET_UNIT" <<EOF
# Managed by claude-user.sh
[Unit]
Description=Block network access for the $ACCOUNT account
After=nftables.service
PartOf=nftables.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=$NFT_BIN -f $NFT_FILE

[Install]
WantedBy=multi-user.target
EOF
	systemctl daemon-reload
	systemctl enable --now "$NET_UNIT"
}

setup_jail_unit() {
	cat >"$UNIT_DIR/$JAIL_UNIT" <<EOF
# Managed by claude-user.sh
[Unit]
Description=Read-only jail for the $ACCOUNT account
RequiresMountsFor=$POOL /srv
Requires=$NET_UNIT
After=$NET_UNIT

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=$SELF up
ExecStop=$SELF down
TimeoutStartSec=180
CPUWeight=20
IOWeight=20

[Install]
WantedBy=multi-user.target
EOF
	systemctl daemon-reload
	systemctl enable "$JAIL_UNIT"
	systemctl start "$JAIL_UNIT" || die "$JAIL_UNIT failed to start; see: journalctl -u $JAIL_UNIT"
}

# Lines sshd -T must show for the account. Prints the ones that are missing.
missing_sshd_settings() {
	local eff want
	eff=$(sshd_effective "$ACCOUNT")
	for want in \
		"allowusers $ACCOUNT" \
		"allowgroups $ACCOUNT" \
		"chrootdirectory $JAIL" \
		"authorizedkeysfile $KEY_DIR/(%u|$ACCOUNT)" \
		"authorizedkeyscommand none" \
		"authorizedprincipalsfile none" \
		"trustedusercakeys none" \
		"authenticationmethods publickey" \
		"passwordauthentication no" \
		"kbdinteractiveauthentication no" \
		"hostbasedauthentication no" \
		"disableforwarding yes" \
		"allowtcpforwarding no" \
		"allowagentforwarding no" \
		"allowstreamlocalforwarding no" \
		"x11forwarding no" \
		"permittunnel no" \
		"permituserrc no"; do
		grep -Eqx -- "$want" <<<"$eff" || say "$want"
	done
}

disable_login_files() { rm -f -- "$SSHD_DROPIN" "$KEY_FILE" "$KEY_FILE.tmp"; }

enable_login() {
	local before_ref before_root missing
	before_ref=$(sshd_effective "$REF_USER")
	before_root=$(sshd_effective root)

	cat >"$SSHD_DROPIN" <<EOF
# Managed by claude-user.sh. Applies only to the $ACCOUNT account.
Match User $ACCOUNT
	# Lets this account past an AllowUsers/AllowGroups list elsewhere in the
	# config. Inside this block the lists apply to its connections only.
	AllowUsers $ACCOUNT
	AllowGroups $ACCOUNT
	ChrootDirectory $JAIL
	AuthorizedKeysFile $KEY_DIR/%u
	AuthorizedKeysCommand none
	AuthorizedPrincipalsFile none
	TrustedUserCAKeys none
	AuthenticationMethods publickey
	PubkeyAuthentication yes
	PasswordAuthentication no
	KbdInteractiveAuthentication no
	HostbasedAuthentication no
	DisableForwarding yes
	AllowAgentForwarding no
	AllowTcpForwarding no
	AllowStreamLocalForwarding no
	X11Forwarding no
	PermitTunnel no
	PermitUserRC no
	PermitTTY yes
EOF
	chmod 0644 -- "$SSHD_DROPIN"

	if ! "$SSHD" -t; then
		disable_login_files
		die "sshd rejected the new config; removed it again"
	fi
	if [ "$(sshd_effective "$REF_USER")" != "$before_ref" ] || [ "$(sshd_effective root)" != "$before_root" ]; then
		disable_login_files
		die "the new sshd config would have changed settings for other accounts; removed it again"
	fi
	missing=$(missing_sshd_settings)
	if [ -n "$missing" ]; then
		disable_login_files
		die "sshd didn't apply these settings for $ACCOUNT, so login stays off:
$missing"
	fi
	if grep -Eq '^(denyusers|denygroups) ' <<<"$(sshd_effective "$ACCOUNT")"; then
		warn "sshd has a DenyUsers/DenyGroups list; if it covers $ACCOUNT, it can't log in"
	fi
	if ! reload_ssh; then
		disable_login_files
		die "reloading ssh failed; removed the new config again"
	fi

	# The key goes in last, once sshd is already running with the chroot.
	install -d -m 0755 -o root -g root -- "$KEY_DIR"
	printf 'from="%s",restrict,pty %s\n' "$FROM_NETS" "$KEY_LINE" >"$KEY_FILE.tmp"
	chmod 0644 -- "$KEY_FILE.tmp"
	mv -f -- "$KEY_FILE.tmp" "$KEY_FILE"
}

apply_install() {
	APPLYING=yes

	if [ ${#PKGS[@]} -gt 0 ]; then
		step "Installing ${PKGS[*]}"
		DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends "${PKGS[@]}"
	fi
	command -v bindfs >/dev/null 2>&1 || die "bindfs still isn't available"

	step "Creating the $ACCOUNT account (uid $ACCOUNT_UID)"
	useradd --system --uid "$ACCOUNT_UID" --user-group --no-create-home --home-dir "/home/$ACCOUNT" \
		--shell /bin/bash --comment "$GECOS" "$ACCOUNT"
	usermod -p '*' "$ACCOUNT" # no password can ever match: key login only
	[ "$(id -u "$ACCOUNT")" = "$ACCOUNT_UID" ] || die "$ACCOUNT didn't get uid $ACCOUNT_UID"
	[ "$(id -nG "$ACCOUNT")" = "$ACCOUNT" ] || die "$ACCOUNT is in other groups: $(id -nG "$ACCOUNT")"
	[ -z "$(pgrep -u "$ACCOUNT_UID" || true)" ] || die "processes are already running as uid $ACCOUNT_UID; pick another with CLAUDE_UID"

	step "Masking its systemd user manager and capping its CPU, memory and disk I/O"
	setup_limits

	step "Building the jail skeleton in $JAIL"
	build_skeleton

	if [ "$NEW_IMG" = yes ]; then
		step "Creating Claude's $HOME_SIZE home"
		create_home_image
	fi

	step "Installing $SELF and $CONF"
	if [ "$(realpath -e -- "$0")" != "$SELF" ]; then
		install -m 0755 -o root -g root -- "$0" "$SELF"
	fi
	write_conf

	step "Blocking its network access"
	setup_network_block

	step "Starting $JAIL_UNIT"
	setup_jail_unit

	step "Setting up the home folder"
	setup_home

	step "Checking everything (login is still off)"
	if ! run_checks; then
		die "$FAILS check(s) failed, so login stays off"
	fi

	step "Switching on SSH login for $ACCOUNT"
	enable_login
	APPLYING=done

	say ""
	say "Done. Claude connects from the Mac with:"
	say "  ssh -i ~/.ssh/hadron_claude -o IdentitiesOnly=yes $ACCOUNT@the-hadron"
	say "Re-run the checks any time:  sudo bash $0 test"
	say ""
	say "The jail's mounts can show up on the panel's Storage page. To hide them,"
	say "add /srv/claude to storage.exclude_mounts in /etc/control-panel/config.yaml."
}

do_install() {
	[ $# -eq 1 ] || die "usage: sudo bash $0 install <public-key-file>"
	require_root
	preflight_install "$1"
	print_install_summary
	confirm "Apply these changes?"
	apply_install
}

# --- checks -------------------------------------------------------------------

run_checks() {
	local m opts prop h out uid port p pid root n dev expected seen socks probe=$POOL/$PROBE_NAME
	FAILS=0
	uid=$(id -u "$ACCOUNT")

	say "   setup:"
	if systemctl is-active --quiet "$JAIL_UNIT"; then pass "$JAIL_UNIT is running"; else fail "$JAIL_UNIT isn't running"; fi
	if [ "$(stat -c '%u %a' -- "$BASE")" = "0 700" ]; then
		pass "$BASE is root-only"
	else
		fail "$BASE should be owned by root with mode 700"
	fi
	if runuser -u nobody -- ls "$VIEW_SRC" >/dev/null 2>&1 || runuser -u nobody -- ls "$JAIL$POOL" >/dev/null 2>&1; then
		fail "other accounts can reach the pool view"
	else
		pass "other accounts can't reach the pool view"
	fi
	if [ "$(systemctl is-enabled "user@$uid.service" 2>/dev/null || true)" = masked ]; then
		pass "no systemd user manager (user@$uid.service is masked)"
	else
		fail "user@$uid.service should be masked"
	fi
	if net_block_loaded; then pass "network block is loaded"; else fail "network block isn't loaded"; fi
	n=0
	for pid in $(pgrep -u "$uid" 2>/dev/null || true); do
		root=$(readlink "/proc/$pid/root" 2>/dev/null || true)
		if [ "$root" != "$JAIL" ]; then
			fail "process $pid runs as uid $uid outside the jail (root ${root:-unknown})"
			n=$((n + 1))
		fi
	done
	if [ "$n" -eq 0 ]; then pass "no $ACCOUNT process runs outside the jail"; fi

	say "   mounts:"
	n=0
	for m in "$BASE" "$JAIL/usr" "$JAIL/etc" "$JAIL/proc" "$JHOME" "$VIEW_SRC" "$SKEL" "$JAIL$POOL"; do
		if ! mountpoint -q -- "$m"; then
			fail "$m isn't mounted"
			n=$((n + 1))
		fi
	done
	if [ "$(fstype_at "$JAIL$POOL")" != tmpfs ]; then
		fail "$JAIL$POOL should be the skeleton (tmpfs)"
		n=$((n + 1))
	fi
	VIEW_DEV=$(mount_info "$VIEW_SRC" | cut -f1)
	while IFS= read -r m; do
		opts=$(mount_opts "$m")
		prop=$(propagation_at "$m")
		if [ "$m" = "$BASE" ]; then
			is_unbindable "$m" || {
				fail "$BASE is a ${prop:-unknown} mount, should be unbindable"
				n=$((n + 1))
			}
		elif [ "$prop" != private ]; then
			fail "$m is a ${prop:-unknown} mount, should be private"
			n=$((n + 1))
		fi
		if ! has_opt "$opts" nosuid; then
			fail "$m allows setuid"
			n=$((n + 1))
		fi
		case $m in
		"$BASE" | "$JHOME" | "$JAIL/proc") ;;
		*)
			if ! has_opt "$opts" ro; then
				fail "$m isn't read-only"
				n=$((n + 1))
			fi
			;;
		esac
		case $m in
		"$SKEL"/* | "$JAIL$POOL"/*)
			dev=$(mount_info "$m" | cut -f1)
			if [ -z "$VIEW_DEV" ] || [ "$dev" != "$VIEW_DEV" ]; then
				fail "$m isn't part of the pool view (device ${dev:-unknown})"
				n=$((n + 1))
			fi
			;;
		esac
	done < <(our_mounts)
	if [ "$n" -eq 0 ]; then
		pass "all $(our_mounts | wc -l) jail mounts are in place, private and nosuid; all but the home are read-only"
		pass "everything shown under $POOL comes from the read-only view"
	fi

	say "   as $ACCOUNT inside the jail:"
	if ! as_claude true >/dev/null 2>&1; then
		fail "can't start a shell in the jail"
		return 1
	fi
	pass "can start a shell"

	if as_claude "ls -A -- $(q "$POOL") | head -n1 | grep -q ." >/dev/null 2>&1; then
		pass "can list $POOL"
	else
		fail "can't list $POOL"
	fi

	# Try to write through a real bound part of the view, not just the skeleton.
	# Jail paths match real paths, so a probe that got through is cleaned up below.
	p=""
	while IFS= read -r m; do
		case $m in "$JAIL$POOL"/*) if [ -d "$m" ]; then p=${m#"$JAIL"}; fi ;; esac
	done < <(our_mounts)
	probe=${p:-$POOL}/$PROBE_NAME
	if [ -e "$probe" ] || [ -L "$probe" ]; then
		fail "$probe already exists; remove it and re-run"
	elif out=$(as_claude "touch -- $(q "$probe")" 2>&1); then
		fail "$ACCOUNT could WRITE to $probe"
		rm -f -- "$probe"
	elif [[ $out == *"Read-only file system"* ]]; then
		pass "can't write in ${p:-$POOL} (read-only file system)"
	else
		fail "writing to ${p:-$POOL} failed, but not because it's read-only: $out"
	fi

	expected=$(kept_users | tr '\0' '\n' | sort)
	seen=$(as_claude "ls -A -- $(q "$USERS_DIR")" 2>/dev/null | sort || true)
	if [ "$seen" = "$expected" ]; then
		pass "sees only these in $USERS_DIR: $(paste -sd' ' - <<<"${seen:-(nothing)}")"
	else
		fail "sees $(paste -sd' ' - <<<"${seen:-(nothing)}") in $USERS_DIR, expected $(paste -sd' ' - <<<"${expected:-(nothing)}")"
	fi
	for h in "${EXTRAS[@]}"; do
		if as_claude "[ ! -e $(q "$h") ] && [ ! -L $(q "$h") ]" >/dev/null 2>&1; then
			pass "can't see $h"
		else
			fail "can see $h"
		fi
	done

	if as_claude 'p=$HOME/.write-probe; touch "$p" && rm -f "$p"' >/dev/null 2>&1; then
		pass "can write in its home"
	else
		fail "can't write in its home"
	fi
	if as_claude 'for p in /srv /opt /var /root /run /boot /mnt; do [ -e "$p" ] && exit 1; done; exit 0' >/dev/null 2>&1; then
		pass "sees none of /srv /opt /var /root /run /boot /mnt"
	else
		fail "can see parts of the real filesystem"
	fi
	if as_claude 'cat /etc/shadow' >/dev/null 2>&1; then fail "can read /etc/shadow"; else pass "can't read /etc/shadow"; fi
	if as_claude 'sudo -n true' >/dev/null 2>&1; then fail "can use sudo"; else pass "can't use sudo"; fi
	if as_claude 'unshare --user true' >/dev/null 2>&1; then
		fail "can create user namespaces (a way out of a chroot)"
	else
		pass "can't create user namespaces"
	fi
	if as_claude 'echo x >/dev/null && head -c1 /dev/urandom >/dev/null' >/dev/null 2>&1; then
		pass "/dev/null and /dev/urandom work"
	else
		fail "/dev/null or /dev/urandom don't work"
	fi

	# Compare against a port root can reach, so a refusal really is the block.
	port=""
	for p in 22 9090; do
		if timeout 3 bash -c "exec 3<>/dev/tcp/127.0.0.1/$p" 2>/dev/null; then
			port=$p
			break
		fi
	done
	if [ -z "$port" ]; then
		say "   (skipped the connection test: nothing listening on 127.0.0.1:22 or :9090)"
	elif as_claude "timeout 3 bash -c 'exec 3<>/dev/tcp/127.0.0.1/$port'" >/dev/null 2>&1; then
		fail "can open network connections (reached 127.0.0.1:$port)"
	else
		pass "can't open network connections (127.0.0.1:$port refused)"
	fi

	# Abstract unix sockets aren't files, so a chroot doesn't hide them.
	socks=$(ss -xlH 2>/dev/null | awk '$5 ~ /^@/ {print $5}' | sort -u | paste -sd' ' - || true)
	if [ -n "$socks" ]; then say "   note: abstract unix sockets it could still reach: $socks"; fi

	[ "$FAILS" -eq 0 ]
}

do_test() {
	local missing
	require_root
	getent passwd "$ACCOUNT" >/dev/null || die "there's no $ACCOUNT account to test"
	[ -n "$NFT_BIN" ] && [ -n "$CHROOT" ] || die "nft or chroot is missing"
	load_conf
	parse_settings
	say "Checking the $ACCOUNT account:"
	run_checks || true
	say "   ssh:"
	if [ -e "$SSHD_DROPIN" ]; then
		missing=$(missing_sshd_settings)
		if [ -z "$missing" ]; then
			pass "sshd applies the chroot and restrictions"
		else
			fail "sshd is missing: $(paste -sd';' - <<<"$missing")"
		fi
	else
		say "   (login is switched off)"
	fi
	say ""
	if [ "$FAILS" -eq 0 ]; then say "All checks passed."; else die "$FAILS check(s) failed"; fi
}

# --- uninstall ----------------------------------------------------------------

purge_files() {
	local f d
	[ -z "$(our_mounts)" ] || die "something is still mounted under $BASE; not deleting anything"
	rm -f -- "$IMG" "$IMG.tmp"
	for f in null zero full random urandom tty fd stdin stdout stderr; do
		if [ -c "$JAIL/dev/$f" ] || [ -L "$JAIL/dev/$f" ]; then rm -f -- "$JAIL/dev/$f"; fi
	done
	for f in tmp bin sbin lib lib32 lib64 libx32; do
		if [ -L "$JAIL/$f" ]; then rm -f -- "$JAIL/$f"; fi
	done
	# Only empty folders go: rmdir refuses anything with content in it.
	for d in "$VIEW_SRC" "$SKEL" "$STAGE" "$JAIL$POOL" "$JAIL/media" "$JHOME" "$JAIL/home" \
		"$JAIL/dev" "$JAIL/proc" "$JAIL/etc" "$JAIL/usr" "$JAIL/bin" "$JAIL/sbin" "$JAIL/lib" \
		"$JAIL/lib32" "$JAIL/lib64" "$JAIL/libx32" "$JAIL" "$BASE"; do
		if [ -d "$d" ] && [ ! -L "$d" ]; then rmdir -- "$d" || warn "left $d in place (not empty)"; fi
	done
}

do_uninstall() {
	local purge=no uid="" f
	case ${1:-} in
	--purge) purge=yes ;;
	"") ;;
	*) die "usage: sudo bash $0 uninstall [--purge]" ;;
	esac
	require_root
	need_cmds awk findmnt umount systemctl userdel loginctl pgrep
	say "This removes the $ACCOUNT account:"
	say "  - switches off its SSH login and ends its sessions"
	say "  - stops and removes $JAIL_UNIT, the network block and the resource limits"
	say "  - removes the account, $CONF and $SELF"
	if [ "$purge" = yes ]; then
		say "  - DELETES Claude's home ($IMG) and the empty jail folders"
	else
		say "  Claude's home ($IMG) is kept. Add --purge to delete it too."
	fi
	say "Nothing on the pool is touched."
	confirm "Remove it?"

	# Find the uid even if the account or the settings file is already gone.
	if getent passwd "$ACCOUNT" >/dev/null; then
		uid=$(id -u "$ACCOUNT")
	elif [ -f "$CONF" ]; then
		uid=$(sed -n 's/^ACCOUNT_UID=\([0-9][0-9]*\)$/\1/p' "$CONF")
	fi
	if [ -z "$uid" ]; then
		for f in "$UNIT_DIR"/user-*.slice.d/"$SLICE_CONF"; do
			[ -e "$f" ] || continue
			uid=${f#"$UNIT_DIR"/user-}
			uid=${uid%%.slice.d/*}
		done
	fi

	step "Switching off SSH login"
	rm -f -- "$KEY_FILE" "$KEY_FILE.tmp"
	if [ -e "$SSHD_DROPIN" ]; then
		rm -f -- "$SSHD_DROPIN"
		"$SSHD" -t || die "'sshd -t' fails after removing $SSHD_DROPIN; check the sshd config before restarting ssh"
		reload_ssh
	fi

	step "Taking the jail down"
	systemctl disable --now "$JAIL_UNIT" 2>/dev/null || true
	end_sessions
	teardown
	[ -z "$(our_mounts)" ] || die "something is still mounted under $BASE; stopped here. Fix that and run uninstall again."

	step "Removing the network block"
	systemctl disable --now "$NET_UNIT" 2>/dev/null || true
	rm -f -- "$UNIT_DIR/$NET_UNIT" "$NFT_FILE"
	if [ -n "$NFT_BIN" ]; then "$NFT_BIN" delete table $NFT_TABLE 2>/dev/null || true; fi

	step "Removing the account"
	if [[ $uid =~ ^[0-9]+$ ]]; then
		systemctl unmask "user@$uid.service" 2>/dev/null || true
		rm -f -- "$UNIT_DIR/user-$uid.slice.d/$SLICE_CONF"
		rmdir --ignore-fail-on-non-empty -- "$UNIT_DIR/user-$uid.slice.d" 2>/dev/null || true
	fi
	rm -f -- "$UNIT_DIR/$JAIL_UNIT"
	systemctl daemon-reload
	if getent passwd "$ACCOUNT" >/dev/null; then userdel "$ACCOUNT"; fi
	rm -f -- "$CONF" "$SELF"

	if [ "$purge" = yes ]; then
		step "Deleting Claude's home and the jail folders"
		purge_files
		say "   (services that started while the jail was up may still hold the image;"
		say "   its space comes back once they restart, or after a reboot at the latest)"
	fi
	say ""
	say "Removed."
}

# --- main ---------------------------------------------------------------------

case ${1:-} in
install)
	shift
	do_install "$@"
	;;
test) do_test ;;
uninstall)
	shift
	do_uninstall "$@"
	;;
up) do_up ;;
down) do_down ;;
*)
	say "usage: sudo bash $0 install <public-key-file>"
	say "       sudo bash $0 test"
	say "       sudo bash $0 uninstall [--purge]"
	say "       (up / down are run by $JAIL_UNIT)"
	exit 2
	;;
esac

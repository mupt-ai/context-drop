# Puts a read-only copy of each of $REPOS at ~/repos/<owner>/<repo> before a hire works. $TOKEN
# downloads them from $BASE and is given to that one git command, which runs in a folder the hire's own
# checkout can't configure.
set -eu
umask 077
repos=$HOME/repos token=$TOKEN
unset TOKEN
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
export HOME="$work" GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1 GIT_TERMINAL_PROMPT=0
printf '#!/bin/sh\ncase "$1" in Username*) echo x-access-token ;; *) printf "%%s\\n" "$TOKEN" ;; esac\n' >"$work/askpass"
chmod 700 "$work/askpass"

download() {
	TOKEN=$token GIT_ASKPASS=$work/askpass GIT_ALLOW_PROTOCOL=https \
		git -c credential.helper= -c http.followRedirects=false "$@"
}

clone() {
	target=$repos/$1 url=$BASE/$1.git
	mkdir "$work/$2"
	cd "$work/$2"
	# An existing checkout is the hire's. Its objects are reused, without the token.
	[ -d "$target/.git" ] && git clone --quiet --template= --bare --local -- "$target" seed
	if [ -d seed ]; then
		download -C seed fetch --quiet --prune --no-recurse-submodules -- "$url" '+refs/heads/*:refs/heads/*'
	else
		download clone --quiet --template= --bare -- "$url" seed
	fi
	# Its branch and uncommitted files stay as they are; only a new checkout is moved into place.
	if [ -d "$target/.git" ]; then
		git -C "$target" -c core.hooksPath=/dev/null fetch --quiet --no-tags --no-recurse-submodules -- "$PWD/seed" '+refs/heads/*:refs/remotes/origin/*'
	elif [ ! -e "$target" ]; then
		mkdir -p "$(dirname "$target")"
		git clone --quiet --template= --no-hardlinks -- seed checkout
		git -C checkout remote set-url origin "$url"
		mv checkout "$target"
	fi
}

# Each in a shell of its own, so one that fails stops neither the others nor set -e within it. It is in
# the foreground, so whatever stops the script stops it too.
failed=0 n=0
set +e
for repo in $REPOS; do
	n=$((n + 1))
	(
		set -e
		clone "$repo" "$n"
	)
	[ $? -eq 0 ] || failed=1
done
exit $failed

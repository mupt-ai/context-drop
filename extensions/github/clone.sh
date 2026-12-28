# Puts a read-only copy of one repository at ~/repos/$REPO before a hire works. $TOKEN downloads it
# and is given to that one git command, which runs in a folder the hire's own checkout can't configure.
set -eu
umask 077
target=$HOME/repos/$REPO token=$TOKEN
unset TOKEN
temp=$(mktemp -d)
trap 'rm -rf "$temp"' EXIT
cd "$temp"
export HOME="$temp" GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1 GIT_TERMINAL_PROMPT=0

# An existing checkout is the hire's. Its objects are reused, without the token.
[ -d "$target/.git" ] && git clone --quiet --template= --bare --local -- "$target" seed

printf '#!/bin/sh\ncase "$1" in Username*) echo x-access-token ;; *) printf "%%s\\n" "$TOKEN" ;; esac\n' >askpass
chmod 700 askpass
download() {
	TOKEN=$token GIT_ASKPASS=$temp/askpass GIT_ALLOW_PROTOCOL=https \
		git -c credential.helper= -c http.followRedirects=false "$@"
}
if [ -d seed ]; then
	download -C seed fetch --quiet --prune --no-recurse-submodules -- "$URL" '+refs/heads/*:refs/heads/*'
else
	download clone --quiet --template= --bare -- "$URL" seed
fi

unset token
# Its branch and uncommitted files stay as they are; only a new checkout is moved into place.
if [ -d "$target/.git" ]; then
	git -C "$target" -c core.hooksPath=/dev/null fetch --quiet --no-tags --no-recurse-submodules -- "$temp/seed" '+refs/heads/*:refs/remotes/origin/*'
elif [ ! -e "$target" ]; then
	mkdir -p "$(dirname "$target")"
	git clone --quiet --template= --no-hardlinks -- "$temp/seed" checkout
	git -C checkout remote set-url origin "$URL"
	mv checkout "$target"
fi

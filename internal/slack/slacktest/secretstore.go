package slacktest

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// security stands in for macOS's security tool: "security -i" reads
// add-generic-password commands from stdin, find-generic-password prints the
// password and exits 44 when there is none, as the real tool does.
const security = `#!/bin/sh
store=@STORE@
printf '%s\n' "$*" >> "$store/argv"
if [ "$1" = "-i" ]; then
	while IFS= read -r line; do
		eval "set -- $line"
		[ "$1" = add-generic-password ] || { echo "security: unknown command $1" >&2; exit 1; }
		shift
		account=; password=
		while [ $# -gt 0 ]; do
			case "$1" in
			-a) account=$2; shift ;;
			-w) password=$2; shift ;;
			esac
			shift
		done
		printf '%s' "$password" > "$store/secret.$account"
	done
	exit 0
fi
[ "$1" = find-generic-password ] || { echo "security: unknown command $1" >&2; exit 1; }
shift
account=
while [ $# -gt 0 ]; do
	case "$1" in
	-a) account=$2; shift ;;
	esac
	shift
done
if [ ! -f "$store/secret.$account" ]; then
	echo "security: SecKeychainSearchCopyNext: The specified item could not be found in the keychain." >&2
	exit 44
fi
cat "$store/secret.$account"
echo
`

// secretTool stands in for Linux's secret-tool: store reads the secret from
// stdin, lookup prints it and exits 1 with no output when there is none.
const secretTool = `#!/bin/sh
store=@STORE@
printf '%s\n' "$*" >> "$store/argv"
cmd=$1
shift
account=
while [ $# -gt 0 ]; do
	case "$1" in
	account) account=$2; shift ;;
	esac
	shift
done
case "$cmd" in
store) cat > "$store/secret.$account" ;;
lookup) [ -f "$store/secret.$account" ] || exit 1; cat "$store/secret.$account" ;;
*) echo "secret-tool: unknown command $cmd" >&2; exit 1 ;;
esac
`

// FakeSecretStore puts scripts named security and secret-tool first on PATH
// and returns the directory where they keep the secrets. The file "argv" there
// holds the command line of each call, one per line. The caller cannot be
// parallel: it sets PATH.
func FakeSecretStore(t testing.TB) string {
	t.Helper()
	store := t.TempDir()
	bin := t.TempDir()
	for name, script := range map[string]string{"security": security, "secret-tool": secretTool} {
		body := strings.ReplaceAll(script, "@STORE@", "'"+store+"'")
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return store
}

// Secret returns the secret that the fake store in store keeps for account;
// "" when it keeps none.
func Secret(t testing.TB, store, account string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(store, "secret."+account))
	if errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

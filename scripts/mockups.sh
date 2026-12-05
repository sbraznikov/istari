#!/bin/sh
# mockups.sh [dir]: makes the pictures <dir>/<name>.png from the screens of
# <dir>/mockups.html with headless Chrome (#443). Each picture is one screen
# frame without its border: 1180x740 CSS pixels at device scale factor 2,
# 2360x1480 pixels. The default dir is docs/tui of this repository.
set -u

# names gives the picture of each frame of mockups.html, in frame order.
names="agents tickets events decisions"

dir=${1:-$(dirname "$0")/../docs/tui}
dir=$(cd "$dir" && pwd) || exit 1
html=$dir/mockups.html

# Each frame must have a name and each name a frame.
frames=$(grep -o 'class="frame"' "$html" | wc -l | tr -d ' ')
set -- $names
if [ "$frames" -gt $# ]; then
	echo "mockups.sh: frame $(($# + 1)) has no name: add it to names in $0" >&2
	exit 1
fi
if [ "$frames" -lt $# ]; then
	shift "$frames"
	echo "mockups.sh: $1 has no frame in $html: remove it from names in $0" >&2
	exit 1
fi

# paths are the places where the script looks for Chrome or Chromium when
# CHROME is not set, one a line.
paths='/Applications/Google Chrome.app/Contents/MacOS/Google Chrome
/Applications/Chromium.app/Contents/MacOS/Chromium
/usr/bin/google-chrome
/usr/bin/google-chrome-stable
/usr/bin/chromium
/usr/bin/chromium-browser'

chrome=${CHROME:-}
if [ -z "$chrome" ]; then
	chrome=$(printf '%s\n' "$paths" | while IFS= read -r p; do
		if [ -x "$p" ]; then
			echo "$p"
			break
		fi
	done)
fi
if [ -z "$chrome" ] || [ ! -x "$chrome" ]; then
	{
		echo "mockups.sh: no Chrome or Chromium found (CHROME=${CHROME:-}). Set CHROME or install it at one of:"
		printf '%s\n' "$paths" | sed 's/^/  /'
	} >&2
	exit 1
fi

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

n=0
for name in $names; do
	n=$((n + 1))
	page=$work/$name.html
	# The n-th frame gets the class shot; the style hides every other part
	# of the page and puts the shot at 0,0 without its border.
	awk -v n="$n" '
		/<\/head>/ {
			print "<style>body{padding:0!important;margin:0!important;overflow:hidden!important}h2,.frame{display:none!important}.frame.shot{display:block!important;border:0!important;border-radius:0!important}</style>"
		}
		/class="frame"/ {
			i++
			if (i == n) sub(/class="frame"/, "class=\"frame shot\"")
		}
		{ print }
	' "$html" >"$page"
	"$chrome" --headless --hide-scrollbars --window-size=1180,740 \
		--force-device-scale-factor=2 --virtual-time-budget=5000 \
		--screenshot="$dir/$name.png" "file://$page" || exit 1
done

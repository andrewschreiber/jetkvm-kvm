#!/bin/bash
# bundle.sh: build jkvmd as ~/Applications/jkvmd.app, signed with the Developer ID, so implair can give
# it its OWN macOS Local Network grant (a bare CLI is silently refused: no prompt, EHOSTUNREACH).
#
# The grant stores the designated requirement (identifier + team), not the binary hash, so a rebuild
# signed the same way keeps it (seen 2026-12-24, macOS 27; on 2026-12-06 it did not). A new binary's first
# connection is refused once ("no route to host"): after a deploy, ask GET /state twice. First time: launch the app in the GUI session
# (cua-driver launch_app, or `open ~/Applications/jkvmd.app`) and click Allow on
# "jkvmd would like to find devices on your local network".
#
# Flags come from ~/Library/Application Support/jkvmd/args (an app is launched without arguments).
set -euo pipefail
cd "$(dirname "$0")/../.."
APP=${APP:-$HOME/Applications/jkvmd.app}
IDENTITY=${IDENTITY:-"Developer ID Application: Andrew Schreiber (2QBT4HF69Q)"}
mkdir -p "$APP/Contents/MacOS"
GOOS=darwin GOARCH=arm64 go build -o "$APP/Contents/MacOS/jkvmd" ./cmd/jkvmd
cat > "$APP/Contents/Info.plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>CFBundleIdentifier</key><string>com.brain.jkvmd</string>
  <key>CFBundleName</key><string>jkvmd</string>
  <key>CFBundleExecutable</key><string>jkvmd</string>
  <key>CFBundlePackageType</key><string>APPL</string>
  <key>CFBundleShortVersionString</key><string>1.0</string>
  <key>CFBundleVersion</key><string>1</string>
  <key>LSUIElement</key><true/>
  <key>LSMinimumSystemVersion</key><string>15.0</string>
  <key>NSLocalNetworkUsageDescription</key><string>jkvmd drives the JetKVM on the local network (frames, keys, clicks for RigValet).</string>
</dict></plist>
PLIST
codesign --force --timestamp=none --options runtime --identifier com.brain.jkvmd --sign "$IDENTITY" "$APP"
codesign --verify --strict "$APP" && codesign -d -r- "$APP" 2>&1 | sed -n 's/^designated => /DR: /p'

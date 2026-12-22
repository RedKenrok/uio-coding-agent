#!/bin/sh
# Signs the release binary and has Apple notarize it.
set -eu
: "${UIO_SIGN_IDENTITY:?set a Developer ID Application identity from your keychain}"
: "${UIO_NOTARY_PROFILE:?set a notarytool keychain profile}"
case "$UIO_SIGN_IDENTITY" in 'Developer ID Application:'*) ;; *) echo 'A Developer ID Application identity is required.' >&2; exit 2 ;; esac
codesign --force --timestamp --options runtime --sign "$UIO_SIGN_IDENTITY" dist/uio-darwin-arm64
codesign --verify --strict --verbose=2 dist/uio-darwin-arm64
ditto -c -k --keepParent dist/uio-darwin-arm64 dist/uio-notary.zip
xcrun notarytool submit dist/uio-notary.zip --keychain-profile "$UIO_NOTARY_PROFILE" --wait --output-format json > dist/notary-result.json
uio_notary_status=$(plutil -extract status raw -o - dist/notary-result.json)
if [ "$uio_notary_status" != Accepted ]; then
  echo 'Notarisation was not accepted; inspect dist/notary-result.json and fetch the notary log.' >&2
  exit 1
fi
# Bare executables cannot carry a stapled ticket; Gatekeeper retrieves their registered ticket online.
spctl --assess --type execute --verbose=2 dist/uio-darwin-arm64

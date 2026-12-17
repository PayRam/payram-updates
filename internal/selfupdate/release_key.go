package selfupdate

// ReleasePublicKey is the Ed25519 public key (32 bytes, standard base64) that
// signs every updater release's SHA256SUMS. A self-update refuses a release
// whose SHA256SUMS this key did not sign, before it runs any of it.
//
// The private key lives only in the UPDATER_RELEASE_SIGNING_KEY secret of this
// repository's GitHub Actions; the release workflow refuses to sign when this
// value does not match it. How to make the key: README.md, "Signed releases".
// Empty: this build cannot update itself (the SSH command still works).
const ReleasePublicKey = "L+YsSJPNyjNIWc5tvbE8qKfMADvaW8u5AHObMGodupo="

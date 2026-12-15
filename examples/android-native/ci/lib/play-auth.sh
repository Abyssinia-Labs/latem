# shellcheck shell=bash
# Which identity uploads to Play. Sourced by android/build.sh, never executed;
# test/scripts/play_auth_test.go runs choose_play_auth on its own.
#
# It is decided before a 25-minute build, and it is never both. With a key and the auth step's file in one job, fastlane would
# use whichever it was handed and the other would sit there looking like the
# one in use: a key nobody thinks is live, or a federated setup that was never
# actually proven. A job that deploys keyless must not hold a key at all, since
# retiring the key is the whole point; one that still needs the key should not
# run the auth step.
#
# Only the auth step's own file counts as keyless: readable, and of type
# external_account, as `latem store check` decides it (A122). A native job
# inherits the agent's environment, so GOOGLE_APPLICATION_CREDENTIALS may name
# a gcloud login or a key file the machine's owner set for other work; beside
# PLAY_SERVICE_ACCOUNT_JSON that is not a second identity for this upload, and
# the keyed path goes on as before.
#
# choose_play_auth sets PLAY_AUTH to keyless or key, or says why neither and
# returns 1. It reads the credentials file's type and nothing else of it.

auth_step_file() {
  [ -n "${GOOGLE_APPLICATION_CREDENTIALS:-}" ] &&
    [ -r "$GOOGLE_APPLICATION_CREDENTIALS" ] &&
    grep -q '"type" *: *"external_account"' "$GOOGLE_APPLICATION_CREDENTIALS"
}

# PLAY_AUTH is the caller's to read.
# shellcheck disable=SC2034
choose_play_auth() {
  if auth_step_file && [ -n "${PLAY_SERVICE_ACCOUNT_JSON:-}" ]; then
    echo "ERROR: both PLAY_SERVICE_ACCOUNT_JSON and the auth step's credentials" >&2
    echo "       (GOOGLE_APPLICATION_CREDENTIALS, external_account) are set." >&2
    echo "       This script uploads with exactly one identity, so it will not guess." >&2
    echo "       Keyless (docs/oidc.md): drop PLAY_SERVICE_ACCOUNT_JSON from the job's" >&2
    echo "       secrets and delete the key in Google Cloud once the keyless run works." >&2
    echo "       Keyed: remove the google-github-actions/auth step from the job." >&2
    return 1
  fi
  if auth_step_file; then
    # The file the auth step wrote holds the job's request secret, not a key,
    # so it is read by fastlane in place and never copied or printed.
    PLAY_AUTH=keyless
  elif [ -n "${PLAY_SERVICE_ACCOUNT_JSON:-}" ]; then
    # build.sh hands fastlane the key file explicitly, so whatever else
    # GOOGLE_APPLICATION_CREDENTIALS names plays no part.
    PLAY_AUTH=key
  elif [ -n "${GOOGLE_APPLICATION_CREDENTIALS:-}" ] && [ ! -r "$GOOGLE_APPLICATION_CREDENTIALS" ]; then
    echo "ERROR: GOOGLE_APPLICATION_CREDENTIALS names a file this step cannot read." >&2
    echo "       Run google-github-actions/auth earlier in this same job, after" >&2
    echo "       actions/checkout (a checkout after it deletes the file)." >&2
    return 1
  elif [ -n "${GOOGLE_APPLICATION_CREDENTIALS:-}" ]; then
    # A gcloud login or a key file would upload as a person or as a key, which
    # is not what the keyless path promises.
    echo "ERROR: GOOGLE_APPLICATION_CREDENTIALS is not an external_account file," >&2
    echo "       so it is not what google-github-actions/auth writes for workload" >&2
    echo "       identity federation. Unset it, or set the auth step's" >&2
    echo "       workload_identity_provider and service_account (docs/oidc.md)." >&2
    return 1
  else
    echo "ERROR: no way to reach Play: set one of" >&2
    echo "       GOOGLE_APPLICATION_CREDENTIALS  run google-github-actions/auth first (docs/oidc.md)" >&2
    echo "       PLAY_SERVICE_ACCOUNT_JSON       a service account key (docs/android.md §2)" >&2
    return 1
  fi
}

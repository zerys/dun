#!/bin/sh
# Run only inside a dedicated, disposable Alpine test system.
set -eu
if [ "$#" -ne 5 ] || [ "${DUN_TEST_ISOLATED:-}" != 1 ]; then
    printf '%s\n' 'Usage in an isolated Alpine test environment:' \
        'DUN_TEST_ISOLATED=1 openrc-integration.sh TEST_BINARY UPSTREAM_DUN HELPER_DUN SING_BOX SUCCESSOR_DUN' >&2
    exit 2
fi
test "$(id -u)" = 0
test -r /etc/alpine-release
test ! -e /etc/dun
test ! -e /usr/local/bin/dun
test ! -e /etc/init.d/dun
test ! -e /etc/init.d/dun-sb
test ! -e /etc/conf.d/dun
if [ ! -e /run/openrc/softlevel ]; then
    openrc default
fi
rc-status --runlevel >/dev/null
DUN_OPENRC_INTEGRATION=1 DUN_TEST_UPSTREAM="$2" DUN_TEST_CANDIDATE="$3" DUN_TEST_SING_BOX="$4" DUN_TEST_SUCCESSOR="$5" \
    "$1" -test.v -test.timeout=4m -test.run '^Test(OpenRCIntegration|SingBoxManagedUserAuthentication|SingBoxManagedUsersAllProtocolConfig)$'

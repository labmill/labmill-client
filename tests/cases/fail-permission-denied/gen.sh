#!/bin/sh
set -eu
printf '#!/bin/sh\ncat /etc/sudoers\n' > "$1/readroot.sh"

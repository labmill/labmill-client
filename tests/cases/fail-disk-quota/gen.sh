#!/bin/sh
set -eu
printf '#!/bin/sh\ndd if=/dev/zero of=/dev/full bs=1k count=1\n' > "$1/fill.sh"

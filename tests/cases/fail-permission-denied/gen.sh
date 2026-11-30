#!/bin/sh
set -eu
printf '#!/bin/sh\necho x > locked.txt\nchmod 000 locked.txt\ncat locked.txt\n' > "$1/readlocked.sh"

#!/bin/bash
# The lab's v3-bad image: this required check always fails, so greenboot
# marks every boot of v3-bad red and rolls the update back.
echo "booty-lab v3-bad: failing on purpose" >&2
exit 1

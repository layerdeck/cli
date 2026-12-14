# The commands, on a linked computer whose printer is printing.
Type "layerdeck status"
Sleep 300ms
Enter
Sleep 5s
Screenshot cli-status.png
Type "clear"
Enter
Sleep 300ms
Type "layerdeck doctor"
Sleep 300ms
Enter
Sleep 6s
Screenshot cli-doctor.png
Type "clear"
Enter
Sleep 300ms
Type "layerdeck ams --serial 01P00A000000001 --dry-run | jq -c '.trays[] | {slot, state, material}'"
Sleep 300ms
Enter
Sleep 6s
Screenshot cli-ams.png
Type "clear"
Enter
Sleep 300ms
Type "layerdeck version -v --short"
Sleep 300ms
Enter
Sleep 4s

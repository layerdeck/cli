# layerdeck init on a new computer: link it, check the printers (Office
# answers nothing), then the background service, the slicer, updates, the
# summary and apply.
Type "layerdeck init"
Sleep 300ms
Enter
Sleep 3s
Screenshot init-account.png
Enter
Sleep 2500ms
Screenshot init-link-code.png
Wait+Screen@60s /Linked\./
Sleep 2s
Screenshot init-linked.png
Enter
Sleep 6s
Screenshot init-printers.png
Enter
Sleep 800ms
Type "12345678"
Sleep 500ms
Enter
Sleep 3s
Screenshot init-trust.png
Type "y"
Sleep 5s
Screenshot init-checked.png
Escape
Sleep 800ms
Down
Sleep 400ms
Enter
Sleep 800ms
Type "12345678"
Sleep 300ms
Enter
Sleep 6s
Screenshot init-failing-check.png
Escape
Sleep 800ms
Space
Sleep 800ms
Screenshot init-printers-chosen.png
Type "n"
Sleep 2s
Screenshot init-background.png
Enter
Sleep 2s
Screenshot init-slicer.png
Enter
Sleep 2s
Screenshot init-updates.png
Enter
Sleep 2s
Screenshot init-summary.png
Enter
Sleep 4s
Screenshot init-applying.png
Sleep 12s
Screenshot init-applied.png
Type "q"
Sleep 1s

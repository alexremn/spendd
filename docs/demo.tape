# The README demo. Recorded with https://github.com/charmbracelet/vhs in a directory holding a
# linux spendd and testdata/demo/{teams.yaml,traces.jsonl,metrics.jsonl,anthropic_cost_report.json}:
#   docker run --rm -v "$PWD":/vhs ghcr.io/charmbracelet/vhs demo.tape
Output demo.gif
Set Shell "bash"
Set FontSize 14
Set Width 1800
Set Height 440
Set Theme "GitHub Dark"
Set TypingSpeed 35ms
Set Padding 20
Hide
Type `export PATH=/vhs:$PATH PS1='$ ' && cd /vhs && clear` Enter
Sleep 1s
Show
Type "spendd analyze --teams teams.yaml --group-by team traces.jsonl metrics.jsonl" Sleep 400ms Enter
Sleep 6s
Type "clear" Enter
Type "spendd reconcile --billing anthropic_cost_report.json --teams teams.yaml traces.jsonl metrics.jsonl" Sleep 400ms Enter
Sleep 8s

# Insert verbatim fragments from the admin page into the client shell.
FNR == NR && /<!-- BEGIN SHARED (BROWSER|DIALOG) -->/ {
    part = $4
    if (++starts[part] != 1 || capture != "") bad = 1
    capture = part
    next
}
FNR == NR && /<!-- END SHARED (BROWSER|DIALOG) -->/ {
    if (capture != $4 || ++ends[$4] != 1) bad = 1
    capture = ""
    next
}
FNR == NR {
    if (capture != "") fragment[capture] = fragment[capture] $0 "\n"
    next
}
/<!-- INSERT SHARED (BROWSER|DIALOG) -->/ {
    part = $4
    if (++inserts[part] != 1 || !length(fragment[part])) bad = 1
    printf "%s", fragment[part]
    next
}
{ print }
END {
    if (bad || ends["BROWSER"] != 1 || ends["DIALOG"] != 1 || inserts["BROWSER"] != 1 || inserts["DIALOG"] != 1) exit 1
}

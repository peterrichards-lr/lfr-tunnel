# Cases for tests/hooks/test-install-ps1-path.sh (#2611). Run after install.ps1's path-functions block.
# Each case prints "PASS <name>" or "FAIL <name>: <got>".
function Check($name, $got, $want) {
  if ($got -ceq $want) { "PASS $name" } else { "FAIL ${name}: got '$got', want '$want'" }
}
$new = 'C:\Users\u\liferay\lfr-tunnel'
$old = 'C:\Users\u\runningpoc\bin'
Check 'legacy removed, new folder first' (Set-PathFirst -PathValue (Remove-PathEntry -PathValue "C:\Windows;$old;C:\Tools" -Remove @($old)) -Dir $new) "$new;C:\Windows;C:\Tools"
Check 'already present later is moved first, not duplicated' (Set-PathFirst -PathValue "C:\Windows;$new;C:\Tools" -Dir $new) "$new;C:\Windows;C:\Tools"
Check 'already first is unchanged' (Set-PathFirst -PathValue "$new;C:\Windows" -Dir $new) "$new;C:\Windows"
Check 'empty PATH' (Set-PathFirst -PathValue '' -Dir $new) $new
Check 'trailing backslash and case still match' (Remove-PathEntry -PathValue "C:\USERS\U\RUNNINGPOC\BIN\;C:\Tools" -Remove @($old)) 'C:\Tools'
Check 'a longer folder that contains the name is kept' (Remove-PathEntry -PathValue "$old-extra;C:\Tools" -Remove @($old)) "$old-extra;C:\Tools"
Check 'empty entries dropped' (Remove-PathEntry -PathValue ';C:\Tools;;' -Remove @()) 'C:\Tools'
Check 'nothing to remove leaves PATH as is' (Remove-PathEntry -PathValue 'C:\A;C:\B' -Remove @()) 'C:\A;C:\B'

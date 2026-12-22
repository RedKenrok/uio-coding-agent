# Sources every library file, so new functions are picked up without editing this list.
for file in lib/*.sh; do
  . "./$file"
done

failures=0
check() {
  name=$1
  want=$2
  shift 2
  got=$("$@" 2>&1)
  if [ "$got" = "$want" ]; then
    echo "PASS $name"
  else
    echo "FAIL $name: got '$got', want '$want'"
    failures=$((failures + 1))
  fi
}

check add 7 add 3 4
check subtract 1 subtract 4 3
check multiply 12 multiply 3 4

if [ "$failures" -ne 0 ]; then
  echo "$failures check(s) failed"
  exit 1
fi
echo "all checks passed"

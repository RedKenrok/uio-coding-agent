# Arithmetic helpers. Each prints its result so callers can capture it with $(...).
add() {
  echo $(( $1 + $2 ))
}

subtract() {
  echo $(( $1 - $2 ))
}

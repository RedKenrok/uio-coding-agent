# Stands in for a noisy build: the output is far larger than the model excerpt, so only
# its head and tail reach the model.
awk 'BEGIN { for (i = 1; i <= 4000; i++) printf "build: step %04d compiling module_%04d.c ... ok\n", i, i }'
echo "build finished: 4000 modules"

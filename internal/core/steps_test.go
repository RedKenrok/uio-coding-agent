package core

import "context"

// withSteps sets the most model requests a test loop may make, which a real run gets from its admission.
func withSteps(loop Loop, steps int) Loop {
	loop.Limits.MaxSteps = steps
	return loop
}

// runCode runs the loop and returns only the exit code of its ending, which most loop tests check.
func runCode(loop Loop, ctx context.Context, run Run) (int, error) {
	ending, err := loop.Run(ctx, run)
	return ending.Code, err
}

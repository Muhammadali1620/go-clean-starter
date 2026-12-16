// Command fasthashpanic is run by tests/utils as a NON-test binary: calling
// UseFastPasswordHashingForTests there must panic.
package main

import "new_project/internal/core/utils"

func main() {
	utils.UseFastPasswordHashingForTests()
}

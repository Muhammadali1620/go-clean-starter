package ops_test

// The ops side of the access module: permgen and the first super admin, local and on the server. This file
// goes with the module (MODULARITY.md).

func init() {
	moduleSafeCases = append(moduleSafeCases, func() []cmdCase {
		return []cmdCase{
			{name: "permgen", want: []string{stub("go", "run", "./cmd/tools/permgen")}},
		}
	})
	moduleDangerCases = append(moduleDangerCases, func() []dangerCase {
		return []dangerCase{
			// The app asks for the password at the terminal; ops passes no value on the line or in the environment.
			{cmdCase{name: "create-super-admin", want: []string{stub("go", "run", "./cmd/app", "-mode", "create-super-admin")}}, true, "yes"},
			// Compose gives the one-off container the terminal (no -T).
			{cmdCase{name: "server-create-super-admin", folder: serverFolder,
				want: []string{dc("run", "--rm", "--entrypoint", "./app", "migrator", "-mode=create-super-admin")}}, true, "yes"},
		}
	})
}

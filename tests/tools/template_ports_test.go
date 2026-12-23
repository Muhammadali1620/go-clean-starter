package tools_test

// templatePorts are this project's own local ports, in the order of new-project.sh's flags: --db-port,
// --test-port, --redis-port, --app-port. The script writes a new project's ports here (this file only: its name
// must not hold the placeholder name, which the script replaces inside every text).
var templatePorts = []string{"5443", "5445", "6389", "8080"}

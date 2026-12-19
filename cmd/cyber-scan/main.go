package main

import terminaltool "github.com/chainreactors/cyber/tools/terminal"

func main() {
	terminaltool.HandleShim(localShimRunners())
	cyber()
}

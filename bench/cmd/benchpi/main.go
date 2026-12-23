// Command benchpi holds the parts of bench/pi.sh that a shell does badly:
// it describes the machine, samples its temperature and throttling state,
// fetches a release's description from a benchnntp on another machine,
// and puts the results file together with a table. See bench/README.md.
//
//	benchpi facts    -dir DIR [-set key=value ...]   one JSON object describing the machine
//	benchpi sample                                   one JSON object: time, temperature, throttling
//	benchpi fetch    -from http://HOST:PORT -out DIR fetch every release's NZB and checksums
//	benchpi assemble -facts F -samples F -runs F -out F [-scrub TEXT ...]
//	benchpi table    FILE                            print the table of a results file
package main

import (
	"fmt"
	"os"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}

	var err error

	switch os.Args[1] {
	case "facts":
		err = factsCmd(os.Args[2:])
	case "sample":
		err = sampleCmd(os.Args[2:])
	case "fetch":
		err = fetchCmd(os.Args[2:])
	case "assemble":
		err = assembleCmd(os.Args[2:])
	case "table":
		err = tableCmd(os.Args[2:])
	default:
		usage()
	}

	if err != nil {
		fmt.Fprintln(os.Stderr, "benchpi:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: benchpi facts|sample|fetch|assemble|table [flags]")
	os.Exit(2)
}

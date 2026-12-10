package main

import (
	"fmt"
	"os"

	"github.com/sirupsen/logrus"

	"github.com/pmalan/mikrotik-rose-csi/driver"
)

func main() {
	logrus.SetFormatter(&logrus.TextFormatter{FullTimestamp: true})

	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "Usage: mikrotik-rose-csi <driver-type>")
		fmt.Fprintln(os.Stderr, "driver-type: controller | node")
		os.Exit(1)
	}

	var err error
	switch os.Args[1] {
	case "controller":
		fmt.Println("Starting Mikrotik Rose CSI Controller Driver")
		err = driver.StartController()
	case "node":
		fmt.Println("Starting Mikrotik Rose CSI Node Driver")
		err = driver.StartNode()
	default:
		err = fmt.Errorf("unknown driver type: %s", os.Args[1])
	}

	if err != nil {
		logrus.WithError(err).Fatal("driver terminated")
	}
}

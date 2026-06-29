package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	usbhid "github.com/buglloc/usbhid"
)

// Combined device database format
type DeviceDatabase struct {
	Devices map[string]DeviceEntry `json:"devices"`
}

type DeviceEntry struct {
	Vid          int    `json:"vid"`
	Pid          int    `json:"pid"`
	UsagePage    int    `json:"usage_page"`
	Usage        int    `json:"usage"`
	Version      int    `json:"version,omitempty"`
	FirmwareFile string `json:"firmware_file,omitempty"`
}

// MCU configurations matching original firmware
type MCUConfig struct {
	UserSize      int `json:"user_size"`
	BootSize      int `json:"boot_size"`
	BootStartAddr int `json:"boot_startaddr"`
}

var mcuConfigs = map[string]MCUConfig{
	"951":   {UserSize: 28, BootSize: 4, BootStartAddr: 0},
	"9520":  {UserSize: 30, BootSize: 2, BootStartAddr: 0x7800},
	"9800":  {UserSize: 16, BootSize: 2, BootStartAddr: 0x7800},
	"AT405": {UserSize: 232, BootSize: 24, BootStartAddr: 0x08000000},
}

const (
	bootloaderVID = 0x5566
	bootloaderPID = 0x0009
	reportID      = 85
)

// validateFirmwareCompatibility checks if the firmware file matches the target device.
// Returns true if compatible, or if user overrides. Returns false if blocked.
// Also detects which device the firmware is for and reports it.
func validateFirmwareCompatibility(db *DeviceDatabase, firmwarePath string, vid, pid int) bool {
	fwName := filepath.Base(firmwarePath)

	// Find which device(s) this firmware belongs to
	var firmwareMatches []string
	for key, entry := range db.Devices {
		if entry.FirmwareFile == fwName {
			firmwareMatches = append(firmwareMatches, key)
		}
	}

	if len(firmwareMatches) == 0 {
		// Firmware file not in DB at all — can't validate, allow
		fmt.Printf("⚠ Firmware %s not found in device database — cannot verify compatibility.\n", fwName)
		fmt.Printf("  Proceeding without validation.\n")
		return true
	}

	// Check if current device matches this firmware
	deviceKey := fmt.Sprintf("%04x_%04x", vid, pid)
	entry, ok := db.Devices[deviceKey]
	if ok && entry.FirmwareFile == fwName {
		// Perfect match
		return true
	}

	// Mismatch — tell user what's going on
	fmt.Printf("\n⚠ Firmware mismatch!\n")
	fmt.Printf("   Connected device: VID=0x%04x PID=0x%04x", vid, pid)
	if ok {
		fmt.Printf(" (expects %s)", entry.FirmwareFile)
	}
	fmt.Printf("\n")
	fmt.Printf("   Firmware file:    %s\n", fwName)
	fmt.Printf("   This firmware is for:\n")
	for _, key := range firmwareMatches {
		if e, ok := db.Devices[key]; ok {
			fmt.Printf("     - VID=0x%04x PID=0x%04x\n", e.Vid, e.Pid)
		}
	}
	fmt.Printf("\nFlash anyway? (yes/no): ")

	var response string
	fmt.Scanln(&response)
	if response == "yes" || response == "y" {
		fmt.Println("Proceeding with flash...")
		return true
	}

	fmt.Println("Update cancelled.")
	return false
}

// safeGet wraps usbhid.Get with panic recovery. The usbhid library can
// panic on macOS when the device list changes mid-enumeration (IOKit race).
// This wrapper catches those panics and returns them as errors instead.
func safeGet(opts ...usbhid.GetOption) (*usbhid.Device, error) {
	var dev *usbhid.Device
	var err error
	func() {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("device enumeration panic: %v", r)
			}
		}()
		dev, err = usbhid.Get(opts...)
	}()
	return dev, err
}

func detectMCUType(vid int) string {
	switch vid {
	case 0x0483:
		return "AT405"
	case 0x342d:
		return "9800"
	case 0x1209:
		return "951"
	default:
		return "9520"
	}
}

func printHelp() {
	fmt.Println("Firmware Updater CLI")
	fmt.Println()
	fmt.Println("Usage:")
	fmt.Println("  firmware-updater scan                          - Scan for connected devices")
	fmt.Println("  firmware-updater update <firmware.bin>         - Update firmware on detected device")
	fmt.Println("  firmware-updater update <firmware.bin> <vid> <pid>  - Update specific device by VID/PID")
	fmt.Println("  firmware-updater help                            - Show this help message")
	fmt.Println()
	fmt.Println("Commands:")
	fmt.Println("  scan    - List connected devices (vendor-specific interface only)")
	fmt.Println("  update  - Flash firmware (auto-detects app or bootloader mode)")
	fmt.Println("  help    - Show this help message")
	fmt.Println()
	fmt.Println("Update protocol:")
	fmt.Println("  1. Detect device (app mode or bootloader mode)")
	fmt.Println("  2. Send bootloader commands via HID output reports")
	fmt.Println("  3. Write firmware in 64-byte chunks")
	fmt.Println("  4. Verify and finalize (device reboots)")
	fmt.Println()
	fmt.Println("Direct VID/PID mode:")
	fmt.Println("  update <file.bin> 0x3938 0x1192   - Update specific device (hex VID/PID with 0x prefix)")
}

func main() {
	if len(os.Args) < 2 {
		printHelp()
		os.Exit(0)
	}

	command := os.Args[1]

	switch command {
	case "help", "--help", "-h":
		printHelp()
	case "scan":
		cmdScan()
	case "update":
		if len(os.Args) < 3 {
			fmt.Println("Error: firmware file required")
			fmt.Println("Usage: update <firmware.bin> [vid] [pid]")
			os.Exit(1)
		}
		firmwarePath := os.Args[2]
		if len(os.Args) >= 5 {
			vid := hexToInt(os.Args[3])
			pid := hexToInt(os.Args[4])
			cmdUpdateWithDevice(firmwarePath, vid, pid)
		} else {
			// First try application device, then bootloader
			if !cmdUpdate(firmwarePath) {
				cmdUpdateBootloader(firmwarePath)
			}
		}
	default:
		fmt.Printf("Unknown command: %s\n", command)
		os.Exit(1)
	}
}

func hexToInt(s string) int {
	var n int
	fmt.Sscanf(s, "0x%x", &n)
	return n
}

// firmwareDeviceKey extracts the device identifier from a firmware filename
// by stripping the version suffix and extension.
// e.g. "3key_v105.bin" -> "3key"
//      "36ae_fe70.bin" -> "36ae_fe70"
//      "AK110M_UK_V101.bin" -> "AK110M_UK"
//      "FK2101.bin" -> "FK2101"
//      "version_101.bin" -> "version"
func firmwareDeviceKey(filename string) string {
	base := strings.TrimSuffix(filepath.Base(filename), filepath.Ext(filename))
	// Strip version suffix: _v105, _V101, _101, etc.
	// Pattern: last underscore followed by optional v/V then all digits.
	// But NOT if suffix looks like a hex PID (e.g. "36ae_fe70" -> keep full name).
	idx := strings.LastIndex(base, "_")
	if idx > 0 {
		suffix := base[idx+1:]
		if len(suffix) > 1 {
			rest := suffix
			if rest[0] == 'v' || rest[0] == 'V' {
				rest = rest[1:]
			}
			if len(rest) > 0 && isAllDigits(rest) {
				return base[:idx]
			}
		}
	}
	return base
}

func isAllDigits(s string) bool {
	if len(s) == 0 {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func loadDeviceDB() (*DeviceDatabase, error) {
	execPath, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("get exec path: %w", err)
	}
	dbPath := filepath.Join(filepath.Dir(execPath), "devices.json")

	data, err := os.ReadFile(dbPath)
	if err != nil {
		// Try current directory
		data, err = os.ReadFile("devices.json")
		if err != nil {
			return nil, fmt.Errorf("read devices.json: %w", err)
		}
	}

	var db DeviceDatabase
	if err := json.Unmarshal(data, &db); err != nil {
		return nil, fmt.Errorf("parse devices.json: %w", err)
	}
	return &db, nil
}

func cmdScan() {
	db, err := loadDeviceDB()
	if err != nil {
		fmt.Printf("Warning: Could not load devices.json: %v\n", err)
		fmt.Println("Scanning all HID devices...")
	}

	var devices []*usbhid.Device
	if db != nil {
		// Enumerate all devices, filter by known VID/PID AND vendor-specific interface (usagePage 0xff00)
		// Only the 0xff00 interface supports the firmware update protocol
		allDevices, err := usbhid.Enumerate()
		if err != nil {
			fmt.Printf("Error enumerating: %v\n", err)
			os.Exit(1)
		}
		for _, dev := range allDevices {
			if dev.UsagePage() != 0xff00 {
				continue
			}
			key := fmt.Sprintf("%04x_%04x", dev.VendorId(), dev.ProductId())
			if _, ok := db.Devices[key]; ok {
				devices = append(devices, dev)
			}
		}
	} else {
		devices, err = usbhid.Enumerate(
			usbhid.WithDeviceFilterFunc(func(d *usbhid.Device) bool {
				return d.UsagePage() == 0xff00
			}),
		)
		if err != nil {
			fmt.Printf("Error enumerating: %v\n", err)
			os.Exit(1)
		}
	}

	if len(devices) == 0 {
		fmt.Println("No devices found.")
		fmt.Println("Make sure your device is connected and you have sufficient permissions.")
		os.Exit(0)
	}

	fmt.Printf("Found %d device(s):\n\n", len(devices))
	for i, dev := range devices {
		key := fmt.Sprintf("%04x_%04x", dev.VendorId(), dev.ProductId())

		info := fmt.Sprintf("  VID: 0x%04x, PID: 0x%04x", dev.VendorId(), dev.ProductId())

		if db != nil {
			if entry, ok := db.Devices[key]; ok {
				if entry.FirmwareFile != "" {
					info += fmt.Sprintf(" (fw: %s, v%d)", entry.FirmwareFile, entry.Version)
				}
			}
		}

		if product := dev.Product(); product != "" {
			info += fmt.Sprintf(" - %s", product)
		}
		if manufacturer := dev.Manufacturer(); manufacturer != "" {
			info += fmt.Sprintf(" [%s]", manufacturer)
		}
		info += fmt.Sprintf(" (usage page: 0x%04x)", dev.UsagePage())

		fmt.Printf("%d. %s\n", i+1, info)
	}
}

func cmdUpdate(firmwarePath string) bool {
	db, err := loadDeviceDB()
	if err != nil {
		fmt.Printf("Error loading device database: %v\n", err)
		os.Exit(1)
	}

	// Find all connected devices by VID/PID and vendor-specific usage page
	var matchedPaths []string

	allDevices, err := usbhid.Enumerate()
	if err != nil {
		fmt.Printf("Error enumerating: %v\n", err)
		os.Exit(1)
	}

	for _, dev := range allDevices {
		if dev.UsagePage() != 0xff00 {
			continue
		}
		// Skip bootloader device
		if dev.VendorId() == bootloaderVID && dev.ProductId() == bootloaderPID {
			continue
		}
		key := fmt.Sprintf("%04x_%04x", dev.VendorId(), dev.ProductId())
		if _, ok := db.Devices[key]; ok {
			matchedPaths = append(matchedPaths, dev.Path())
		}
	}

	if len(matchedPaths) == 0 {
		fmt.Println("No application device found. Checking for bootloader...")
		return false
	}

	// If multiple devices, auto-select the one matching the firmware file
	targetPath := matchedPaths[0]
	if len(matchedPaths) > 1 {
		fwPrefix := firmwareDeviceKey(filepath.Base(firmwarePath))
		var autoSelected bool
		for _, dev := range allDevices {
			if dev.UsagePage() != 0xff00 {
				continue
			}
			key := fmt.Sprintf("%04x_%04x", dev.VendorId(), dev.ProductId())
			if entry, ok := db.Devices[key]; ok {
				devPrefix := firmwareDeviceKey(entry.FirmwareFile)
				if devPrefix == fwPrefix {
					targetPath = dev.Path()
					autoSelected = true
					fmt.Printf("Multiple devices found. Auto-selected: VID=0x%04x PID=0x%04x (matches %s)\n",
						dev.VendorId(), dev.ProductId(), fwPrefix)
					break
				}
			}
		}
		if !autoSelected {
			fwName := filepath.Base(firmwarePath)
			fmt.Printf("\n⚠ Multiple devices connected:\n")
			for _, dev := range allDevices {
				if dev.UsagePage() != 0xff00 {
					continue
				}
				key := fmt.Sprintf("%04x_%04x", dev.VendorId(), dev.ProductId())
				if entry, ok := db.Devices[key]; ok {
					fmt.Printf("   VID=0x%04x PID=0x%04x (expects %s)\n", dev.VendorId(), dev.ProductId(), entry.FirmwareFile)
				}
			}
			fmt.Printf("\nFirmware %s does not match any connected device.\n", fwName)
			fmt.Printf("Use: ./firmware-updater update <firmware> --vid 0xXXXX --pid 0xXXXX\n")
			os.Exit(1)
		}
	}

	// Open the device by path (required when multiple interfaces share VID/PID)
	dev, err := safeGet(
		usbhid.WithDeviceFilterFunc(func(d *usbhid.Device) bool {
			return d.Path() == targetPath
		}),
		usbhid.WithOpen(true, true),
	)
	if err != nil {
		fmt.Printf("Error opening device: %v\n", err)
		os.Exit(1)
	}
	defer dev.Close()

	fmt.Printf("Found device: VID=0x%04x PID=0x%04x (feature: %d, output: %d)\n",
		dev.VendorId(), dev.ProductId(), dev.GetFeatureReportLength(), dev.GetOutputReportLength())

	if !validateFirmwareCompatibility(db, firmwarePath, int(dev.VendorId()), int(dev.ProductId())) {
		os.Exit(1)
	}

	performUpdate(dev, firmwarePath, int(dev.VendorId()), int(dev.ProductId()))
	return true
}

func cmdUpdateBootloader(firmwarePath string) {
	// Bootloader mode: VID=0x5566, PID=0x0009 (single interface, no usage page filter needed)
	dev, err := safeGet(
		usbhid.WithVidFilter(bootloaderVID),
		usbhid.WithPidFilter(bootloaderPID),
		usbhid.WithOpen(true, true),
	)
	if err != nil {
		fmt.Printf("No bootloader device found: %v\n", err)
		os.Exit(1)
	}
	defer dev.Close()

	fmt.Printf("Found bootloader: VID=0x%04x PID=0x%04x (feature: %d, output: %d)\n",
		dev.VendorId(), dev.ProductId(), dev.GetFeatureReportLength(), dev.GetOutputReportLength())
	performUpdateBootloader(dev, firmwarePath)
}

func cmdUpdateWithDevice(firmwarePath string, vid, pid int) {
	// For bootloader VID/PID, open without usage page filter.
	// For app-mode devices, filter by vendor-specific usage page (0xff00).
	isBootloader := vid == bootloaderVID && pid == bootloaderPID

	dev, err := safeGet(
		usbhid.WithVidFilter(uint16(vid)),
		usbhid.WithPidFilter(uint16(pid)),
		usbhid.WithDeviceFilterFunc(func(d *usbhid.Device) bool {
			if isBootloader {
				return true
			}
			return d.UsagePage() == 0xff00
		}),
		usbhid.WithOpen(true, true),
	)
	if err != nil {
		fmt.Printf("Error opening device VID=0x%04x PID=0x%04x: %v\n", vid, pid, err)
		os.Exit(1)
	}
	defer dev.Close()

	fmt.Printf("Device: VID=0x%04x PID=0x%04x\n", vid, pid)

	if !isBootloader {
		db, err := loadDeviceDB()
		if err == nil {
			if !validateFirmwareCompatibility(db, firmwarePath, vid, pid) {
				os.Exit(1)
			}
		}
	}

	if isBootloader {
		performUpdateBootloader(dev, firmwarePath)
	} else {
		performUpdate(dev, firmwarePath, vid, pid)
	}
}

func performUpdateBootloader(bootDev *usbhid.Device, firmwarePath string) {
	firmwareData, err := os.ReadFile(firmwarePath)
	if err != nil {
		fmt.Printf("Error reading firmware: %v\n", err)
		os.Exit(1)
	}

	// Bootloader MCU config (VID 0x5566 not in standard table; default to 9520)
	config := mcuConfigs["9520"]
	mcuType := "9520 (bootloader)"

	// Check if this matches a known bootloader based on original app MCU
	// The bootloader always uses 9520-compatible protocol
	userSize := 1024 * config.UserSize
	bootSize := 1024 * config.BootSize
	bootStartAddr := config.BootStartAddr

	var startAddr, writeLength int
	var writeData []byte

	if bootStartAddr == 0 {
		startAddr = bootSize
		if len(firmwareData) > bootSize {
			writeData = firmwareData[bootSize : bootSize+userSize]
		} else {
			writeData = firmwareData
		}
	} else {
		startAddr = 0
		if len(firmwareData) > userSize {
			writeData = firmwareData[:userSize]
		} else {
			writeData = firmwareData
		}
	}
	writeLength = len(writeData)

	fmt.Printf("[BOOTLOADER] MCU: %s, Firmware: %d bytes\n", mcuType, len(firmwareData))
	fmt.Printf("[BOOTLOADER] Start address: 0x%04x, Write length: %d bytes\n", startAddr, writeLength)

	// Step 1: Connect to bootloader
	fmt.Println("[BOOTLOADER] Step 1: Connecting to bootloader...")
	connectData := make([]byte, 8)
	connectData[0] = reportID
	connectData[1] = 255
	connectData[2] = 1
	connectData[3] = 0
	err = sendCommand(bootDev, connectData)
	if err != nil {
		fmt.Printf("[BOOTLOADER] Error connecting: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("[BOOTLOADER]   Connected ✓")
	time.Sleep(200 * time.Millisecond)

	// Step 2: Start write ROM
	fmt.Println("[BOOTLOADER] Step 2: Starting write ROM...")
	addrHi := byte((startAddr >> 8) & 0xFF)
	addrLo := byte(startAddr & 0xFF)
	lenHi := byte((writeLength >> 8) & 0xFF)
	lenLo := byte(writeLength & 0xFF)
	writeRomData := make([]byte, 8)
	writeRomData[0] = reportID
	writeRomData[1] = 255
	writeRomData[2] = 2
	writeRomData[3] = 4
	writeRomData[4] = addrHi
	writeRomData[5] = addrLo
	writeRomData[6] = lenHi
	writeRomData[7] = lenLo
	err = sendCommand(bootDev, writeRomData)
	if err != nil {
		fmt.Printf("[BOOTLOADER] Error starting write: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("[BOOTLOADER]   Write started ✓")
	time.Sleep(200 * time.Millisecond)

	// Step 3: Write firmware in 64-byte chunks
	fmt.Println("[BOOTLOADER] Step 3: Writing firmware...")
	chunkSize := 64
	totalChunks := (writeLength + chunkSize - 1) / chunkSize

	for i := 0; i < writeLength; i += chunkSize {
		end := i + chunkSize
		if end > writeLength {
			end = writeLength
		}
		chunk := make([]byte, 64)
		copy(chunk, writeData[i:end])

		if err := sendCommand(bootDev, chunk); err != nil {
			fmt.Printf("\n[BOOTLOADER] Error writing chunk %d/%d: %v\n", i/chunkSize+1, totalChunks, err)
			os.Exit(1)
		}

		percent := (i + chunkSize) * 100 / writeLength
		if percent > 100 {
			percent = 100
		}
		fmt.Printf("\r  Progress: %d%% (%d/%d chunks)", percent, i/chunkSize+1, totalChunks)
	}
	fmt.Println()
	fmt.Println("[BOOTLOADER]   Data written ✓")

	// Step 4: Check/verify ROM (fire-and-forget, bootloader verifies internally)
	fmt.Println("[BOOTLOADER] Step 4: Verifying...")
	checkRomData := make([]byte, 8)
	checkRomData[0] = reportID
	checkRomData[1] = 255
	checkRomData[2] = 4
	checkRomData[3] = 0
	if err := sendCommand(bootDev, checkRomData); err != nil {
		fmt.Printf("[BOOTLOADER]   Verify command failed: %v\n", err)
	} else {
		fmt.Println("[BOOTLOADER]   Verify command sent ✓")
	}
	time.Sleep(200 * time.Millisecond)

	// Step 5: End update (reboot to application)
	fmt.Println("[BOOTLOADER] Step 5: Finalizing...")
	endUpdateData := make([]byte, 8)
	endUpdateData[0] = reportID
	endUpdateData[1] = 255
	endUpdateData[2] = 5
	endUpdateData[3] = 1
	endUpdateData[4] = 1
	err = sendCommand(bootDev, endUpdateData)
	if err != nil {
		fmt.Printf("[BOOTLOADER] Error finalizing: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("[BOOTLOADER]   Finalized ✓")
	time.Sleep(200 * time.Millisecond)

	fmt.Println("\n✓ Firmware update completed successfully!")
	fmt.Println("Device will reboot to application mode.")
}

func performUpdate(dev *usbhid.Device, firmwarePath string, vid, pid int) {
	// Read firmware file
	firmwareData, err := os.ReadFile(firmwarePath)
	if err != nil {
		fmt.Printf("Error reading firmware: %v\n", err)
		os.Exit(1)
	}

	mcuType := detectMCUType(vid)
	config, ok := mcuConfigs[mcuType]
	if !ok {
		config = mcuConfigs["9520"]
		mcuType = "9520"
	}

	fmt.Printf("MCU: %s, Firmware: %d bytes\n", mcuType, len(firmwareData))

	// Calculate write parameters
	userSize := 1024 * config.UserSize
	bootSize := 1024 * config.BootSize
	bootStartAddr := config.BootStartAddr

	var startAddr, writeLength int
	var writeData []byte

	if bootStartAddr == 0 {
		// Bootloader at start, write user code section
		startAddr = bootSize
		if len(firmwareData) > bootSize {
			writeData = firmwareData[bootSize : bootSize+userSize]
		} else {
			writeData = firmwareData
		}
	} else {
		// Bootloader at end, write from start
		startAddr = 0
		if len(firmwareData) > userSize {
			writeData = firmwareData[:userSize]
		} else {
			writeData = firmwareData
		}
	}
	writeLength = len(writeData)

	fmt.Printf("Start address: 0x%04x, Write length: %d bytes\n", startAddr, writeLength)

	// Step 1: Send startUpdate command to reboot device into bootloader
	fmt.Println("Step 1: Sending update command to device...")
	startUpdateData := make([]byte, 8)
	startUpdateData[0] = reportID
	startUpdateData[1] = 255
	startUpdateData[2] = 0
	startUpdateData[3] = 0
	if err := sendCommand(dev, startUpdateData); err != nil {
		fmt.Printf("Error sending startUpdate: %v\n", err)
		os.Exit(1)
	}

	// Close device (it's rebooting)
	dev.Close()
	fmt.Println("Device rebooting into bootloader...")

	// Step 2: Wait for bootloader device
	fmt.Println("Step 2: Waiting for bootloader device...")
	time.Sleep(500 * time.Millisecond)

	var bootDev *usbhid.Device
	for attempt := 0; attempt < 50; attempt++ {
		d, e := safeGet(
			usbhid.WithVidFilter(bootloaderVID),
			usbhid.WithPidFilter(bootloaderPID),
			usbhid.WithOpen(true, true),
		)
		if e == nil {
			bootDev = d
			break
		}
		time.Sleep(200 * time.Millisecond)
	}

	if bootDev == nil {
		fmt.Println("Error: Bootloader device not found after 10 seconds")
		os.Exit(1)
	}

	fmt.Println("Bootloader found!")
	defer bootDev.Close()

	// Step 3: Connect to bootloader
	fmt.Println("Step 3: Connecting to bootloader...")
	connectData := make([]byte, 8)
	connectData[0] = reportID
	connectData[1] = 255
	connectData[2] = 1
	connectData[3] = 0
	if err := sendCommand(bootDev, connectData); err != nil {
		fmt.Printf("Error connecting to bootloader: %v\n", err)
		os.Exit(1)
	}
	time.Sleep(200 * time.Millisecond)

	// Step 4: Start write ROM
	fmt.Println("Step 4: Starting write ROM...")
	addrHi := byte((startAddr >> 8) & 0xFF)
	addrLo := byte(startAddr & 0xFF)
	lenHi := byte((writeLength >> 8) & 0xFF)
	lenLo := byte(writeLength & 0xFF)
	writeRomData := make([]byte, 8)
	writeRomData[0] = reportID
	writeRomData[1] = 255
	writeRomData[2] = 2
	writeRomData[3] = 4
	writeRomData[4] = addrHi
	writeRomData[5] = addrLo
	writeRomData[6] = lenHi
	writeRomData[7] = lenLo
	if err := sendCommand(bootDev, writeRomData); err != nil {
		fmt.Printf("Error starting write ROM: %v\n", err)
		os.Exit(1)
	}
	time.Sleep(200 * time.Millisecond)

	// Step 5: Write firmware data in 64-byte chunks
	fmt.Println("Step 5: Writing firmware data...")
	chunkSize := 64
	totalChunks := (writeLength + chunkSize - 1) / chunkSize

	for i := 0; i < writeLength; i += chunkSize {
		end := i + chunkSize
		if end > writeLength {
			end = writeLength
		}
		chunk := writeData[i:end]

		if err := sendCommand(bootDev, chunk); err != nil {
			fmt.Printf("\nError writing chunk %d/%d: %v\n", i/chunkSize+1, totalChunks, err)
			os.Exit(1)
		}

		percent := (i + chunkSize) * 100 / writeLength
		if percent > 100 {
			percent = 100
		}
		fmt.Printf("\r  Progress: %d%% (%d/%d chunks)", percent, i/chunkSize+1, totalChunks)
	}
	fmt.Println()

	// Step 6: Check/verify ROM (fire-and-forget, bootloader verifies internally)
	fmt.Println("Step 6: Verifying...")
	checkRomData := make([]byte, 8)
	checkRomData[0] = reportID
	checkRomData[1] = 255
	checkRomData[2] = 4
	checkRomData[3] = 0
	if err := sendCommand(bootDev, checkRomData); err != nil {
		fmt.Printf("Step 6 verify command failed: %v\n", err)
	} else {
		fmt.Println("   Verify command sent ✓")
	}
	time.Sleep(200 * time.Millisecond)

	// Step 7: End update
	fmt.Println("Step 7: Finalizing...")
	endUpdateData := make([]byte, 8)
	endUpdateData[0] = reportID
	endUpdateData[1] = 255
	endUpdateData[2] = 5
	endUpdateData[3] = 1
	endUpdateData[4] = 1
	if err := sendCommand(bootDev, endUpdateData); err != nil {
		fmt.Printf("Error ending update: %v\n", err)
		os.Exit(1)
	}
	time.Sleep(200 * time.Millisecond)

	fmt.Println("\nFirmware update completed successfully!")
}

// sendCommand sends a bootloader command as an output report without
// reading a response. Use this for commands where the response is not
// immediately needed (most bootloader commands).
func sendCommand(dev *usbhid.Device, data []byte) error {
	if err := dev.SetOutputReport(0, data); err != nil {
		return fmt.Errorf("send command: %w", err)
	}
	return nil
}

// sendCommandWithResponse sends a bootloader command and reads the input
// report response with a timeout. Used for verification steps.
func sendCommandWithResponse(dev *usbhid.Device, data []byte, timeout time.Duration) ([]byte, error) {
	if err := dev.SetOutputReport(0, data); err != nil {
		return nil, fmt.Errorf("send command: %w", err)
	}

	type result struct {
		id   byte
		resp []byte
		err  error
	}

	ch := make(chan result, 1)
	go func() {
		id, resp, err := dev.GetInputReport()
		ch <- result{id, resp, err}
	}()

	select {
	case r := <-ch:
		_ = r.id
		return r.resp, r.err
	case <-time.After(timeout):
		return nil, fmt.Errorf("timeout waiting for input report response")
	}
}

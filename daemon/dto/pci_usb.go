package dto

import "time"

// PCIDevice represents a host PCI function discovered from sysfs, optionally
// enriched with friendly names from lspci and Unraid's VFIO passthrough config.
type PCIDevice struct {
	Address        string `json:"address" example:"0000:01:00.0"`
	VendorID       string `json:"vendor_id" example:"10de"`
	DeviceID       string `json:"device_id" example:"1b80"`
	ClassCode      string `json:"class_code" example:"030000"`
	VendorName     string `json:"vendor_name,omitempty" example:"NVIDIA Corporation"`
	DeviceName     string `json:"device_name,omitempty" example:"GP104 [GeForce GTX 1080]"`
	ClassName      string `json:"class_name,omitempty" example:"VGA compatible controller"`
	IOMMUGroup     *int   `json:"iommu_group,omitempty" example:"12"`
	Driver         string `json:"driver,omitempty" example:"vfio-pci"`
	VFIOBound      bool   `json:"vfio_bound" example:"true"`
	VFIOConfigured bool   `json:"vfio_configured" example:"true"`
}

// PCIDeviceList is the response envelope for GET /api/v1/hardware/pci.
type PCIDeviceList struct {
	Devices   []PCIDevice `json:"devices"`
	Count     int         `json:"count" example:"2"`
	Timestamp time.Time   `json:"timestamp"`
}

// USBDevice represents an attached host USB device discovered from sysfs,
// optionally enriched with a description from lsusb. USB serial numbers are
// intentionally excluded for privacy.
type USBDevice struct {
	Bus          int    `json:"bus" example:"1"`
	Device       int    `json:"device" example:"2"`
	VendorID     string `json:"vendor_id" example:"0781"`
	ProductID    string `json:"product_id" example:"5567"`
	Manufacturer string `json:"manufacturer,omitempty" example:"SanDisk"`
	Product      string `json:"product,omitempty" example:"Cruzer Blade"`
	Description  string `json:"description,omitempty" example:"SanDisk Corp. Cruzer Blade"`
	Speed        string `json:"speed,omitempty" example:"480"`
	Class        string `json:"class,omitempty" example:"00"`
	MaxPower     string `json:"max_power,omitempty" example:"200mA"`
}

// USBDeviceList is the response envelope for GET /api/v1/hardware/usb.
type USBDeviceList struct {
	Devices   []USBDevice `json:"devices"`
	Count     int         `json:"count" example:"2"`
	Timestamp time.Time   `json:"timestamp"`
}

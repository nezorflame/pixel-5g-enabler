// Command pixel-5g-enabler builds a KernelSU/Magisk module that enables 5G on a Pixel for an unsupported carrier.
//
// It takes the modem carrier DB (vendor.img:/firmware/carrierconfig/cfg.db) from a Google
// factory image, maps the carrier to a 5G-capable modem profile in `confmap`, and packs the
// result as a systemless overlay module.
//
// cfg.db carrier ids are Android CarrierIds, so the carrier is read from the phone over adb
// (mSpecificCarrierId, falling back to mMnoCarrierId), or given with -carrier-id.
package main

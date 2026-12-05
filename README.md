# pixel-5g-enabler

Builds a KernelSU/Magisk module that turns on 5G on a Google Pixel (Tensor / Shannon modem)
for a carrier that Google's modem config doesn't know about.

## Why

The Pixel modem (`rild_exynos`) reads its carrier settings from
`/vendor/firmware/carrierconfig/cfg.db`. A carrier with no row in the `confmap` table falls back
to the `wildcard` profile, which has no 5G. Props, carrier-config overrides and LSPosed hooks
all act in the Android framework and never reach the modem, so they can show a 5G toggle
but can't make the modem use NR.

This tool takes `cfg.db` from the matching factory image, adds a `confmap` row that maps your
carrier to a 5G-capable profile (`it_iliad` by default), and packs it as a systemless overlay module.

## Usage

Needs Go 1.27+, `adb`, and `debugfs` (from `e2fsprogs`). You also need `simg2img` if the vendor image is sparse.
Works on macOS and Linux:

| OS | Install |
|----|---------|
| macOS | `brew install e2fsprogs android-platform-tools` (`simg2img`: `brew install simg2img`) |
| Arch / CachyOS | `sudo pacman -S e2fsprogs android-tools` (both `adb` and `simg2img`) |
| Debian / Ubuntu | `sudo apt install e2fsprogs adb android-sdk-libsparse-utils` |
| Fedora | `sudo dnf install e2fsprogs android-tools` |

1. Download the **factory image** for the exact build your phone runs from
   <https://developers.google.com/android/images> (or the beta images page).
2. Plug in the phone with USB debugging on and your SIM active.
3. Build and run:

```sh
go build -o pixel-5g-enabler .                           # or: go install github.com/nezorflame/pixel-5g-enabler@latest
./pixel-5g-enabler image.zip                             # reads the carrier id over adb (asks if no phone)
./pixel-5g-enabler image.zip -carrier-id 1937
./pixel-5g-enabler image.zip -carrier-id 1937,1939       # several carriers in one module (dual SIM)
./pixel-5g-enabler image.zip -profile wildcard_5g        # a bad name lists the available profiles
./pixel-5g-enabler image.zip -wildcard                   # remap the fallback for every unknown SIM
./pixel-5g-enabler image.zip -skip-fingerprint-check     # skip fingerprint check (breaks module auto-disabling after OTA)
```

1. Install the zip from `./out` (or `-out DIR`) with your root manager and reboot.

The carrier id is the Android CarrierId (`dumpsys activity service com.android.phone`, field
`mSpecificCarrierId`). If a carrier already has its own modem profile, the tool won't replace it without `-force`.
With several phones attached, set `ANDROID_SERIAL`.

## Safety

- The module is tied to one vendor build fingerprint. It won't install on another
  device or build, and it should switch itself off after an OTA (not yet tested). Rebuild it from the new factory image.
- To undo, remove the module and reboot. Nothing is written to `/vendor`.
- Don't share built zips or `cfg.db`: they contain Google firmware files.

## Tested

- Pixel 10 Pro (`blazer`), Android 17 beta CP41.260828.004.A8, SukiSU + Hybrid Mount.
  Team Telecom Armenia (283-01, carrier id 1937): 5G NSA (LTE b28 + NR n1) confirmed.
- Pixel 6a (`bluejay`). Android 16 BP4A.251205.006, KernelSU-Next + meta-overlayfs.
  Viva Armenia (283-05, carrier id 1939): 5G NSA (LTE b3 + NR n40) confirmed.
- Other Pixels, carriers or root managers: not tested. Only ext4 vendor images are supported.

Run the tests with `go test ./...`.

## Credits

- [Pixel IMS](https://github.com/kyujin-cho/pixel-volte-patch) and [Pixel-IMS-5G](https://github.com/barrylk/Pixel-IMS-5G)
  override the framework carrier config; this project patches the modem side instead.

{ pkgs ? import <nixpkgs> {} }:

pkgs.mkShell {
  packages = with pkgs; [
    go
    android-tools # provides adb and simg2img
    e2fsprogs     # provides debugfs
  ];
}

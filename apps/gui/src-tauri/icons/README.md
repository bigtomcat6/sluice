# Sluice application icon

`source.png` is the approved raster master: an ivory M-shaped routing mark on
an olive rounded-square tile, with a transparent exterior. Keep its existing
padding and transparency when exporting.

The macOS bundle uses `icon.icns`; the PNG variants supply the Tauri application
icon at standard and Retina sizes. The source replaces the old gray placeholder
`source.svg`.

To regenerate with the project's pinned Tauri CLI, run from `apps/gui`:

```sh
icon_output_dir=$(mktemp -d /tmp/sluice-icons.XXXXXX)
bun run tauri icon src-tauri/icons/source.png --output "$icon_output_dir"
cp "$icon_output_dir/32x32.png" "$icon_output_dir/128x128.png" \
  "$icon_output_dir/128x128@2x.png" "$icon_output_dir/icon.icns" src-tauri/icons/
```

The CLI also emits assets for other platforms in the temporary directory; only
the assets used by this macOS application are copied into the project.

# TUI mockups

The interactive inbox is `inbox.png`. The mockups are part of the spec (`docs/design.md`, section 10.0). The source is `mockups.html`. The pictures `*.png` show its screens.

## Rule

When you change `mockups.html`, make the pictures again in the same commit:

```sh
sh scripts/mockups.sh
```

The script makes one picture for each screen frame of `mockups.html`, in the order of the frames: `agents.png`, `tickets.png`, `decisions.png`. Each picture is 2360x1480 pixels: the frame at 1180x740 CSS pixels and device scale factor 2, without its border.

## Chrome

The script uses headless Chrome or Chromium. It uses the path in `CHROME`. If `CHROME` is not set, it uses the first program that it finds in its fixed list of paths. If it finds no program, it stops and shows the paths.

## A new screen

When you add, remove or move a frame, change the name list `names` in `scripts/mockups.sh` too. The script stops before Chrome starts when a frame has no name or a name has no frame.

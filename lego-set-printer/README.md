# LEGO Set Printer

Type a LEGO set number and get 3D print files for every brick in the set. `LegoSetPrinter.exe` is the whole app. Nothing has to be installed.

## Start the app

1. Put `LegoSetPrinter.exe` anywhere on your PC, for example on the desktop.
2. Double-click it.
3. Windows may show a blue window: **Windows protected your PC**. It appears because the app is not signed. A signature is a paid certificate that tells Windows who made a program. The warning does not mean that a virus was found. Click **More info**, then **Run anyway**.
4. The first start downloads the set lists and 3D brick shapes, about 160 MB. This happens once.

## Print the test bricks first

1. Click **Print test bricks**, then **Open in Bambu Studio**.
2. Choose the printer **Bambu Lab A2L** with the 0.4 mm nozzle, your PLA filament, and **0.20mm Standard**.
3. Click **Slice plate**, then **Print plate**.
4. Let the plate cool, take the two bricks off and press them together.

If they do not fit well, change one setting in Bambu Studio: under **Process**, stay on **Global**, turn on **Advanced**, open the **Quality** tab and find **X-Y contour compensation** under **Precision**.

| The bricks are | Type |
| --- | --- |
| Too tight | `-0.05`, and `-0.1` if they are still too tight |
| Too loose | `0.05` |

Print the test bricks again. When they fit, use the same number for every plate. Never change the scale.

## Print a set

1. Under **My colors**, tick the filament you have.
2. Pick a set from the list, or type a number (`75192` or `75192-1`) or a name (`Porsche`).
3. Check the colors. Each color you do not have is swapped for the closest one you have. You can change every swap.
4. Choose **Neat rows** or **As full as possible**.
5. Untick bricks you do not want and click **Make print files**.
6. Click **Open in Bambu Studio** under a plate, check it, slice it and print it.

The files are saved in `Documents\LEGO Set Printer`, in a folder named after the set. A text file there lists every plate, every color swap and everything that was left out.

## Good settings to start with

- Layer height 0.20 mm. Use 0.12 mm for smoother bricks.
- PLA filament. Rubber parts need TPU, or tick **I don't have TPU filament** to print them in PLA.
- Leave **Enable support** off. The files switch supports on for the bricks that need them. If Bambu Studio still says that a brick has **floating regions**, click the link in the message, tick **Enable support** for that brick and slice again.

## Good to know

- Only official sets are in the list. Fan-made designs are not in the free data.
- Printed bricks grip differently from real ones and are not a safe replacement for small children.
- To remove the app, delete the .exe and the folder `%LOCALAPPDATA%\LegoSetPrinter`.

## Build it yourself

You need Go 1.24 or newer. In this folder:

```
go test .
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -H windowsgui" -o LegoSetPrinter.exe .
```

## Credits

Set lists and pictures: [Rebrickable](https://rebrickable.com). Brick shapes: [LDraw.org Parts Library](https://www.ldraw.org), CC BY 4.0. LEGO is a trademark of the LEGO Group, which does not sponsor or endorse this app. For personal use.

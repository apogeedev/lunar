import AppKit

let width = 600
let height = 520
guard CommandLine.arguments.count == 2 else {
    FileHandle.standardError.write(Data("Usage: swift render-unsigned.swift <output-directory>\n".utf8))
    exit(2)
}
let output = URL(fileURLWithPath: CommandLine.arguments[1], isDirectory: true)

func color(_ red: Int, _ green: Int, _ blue: Int) -> NSColor {
    NSColor(srgbRed: Double(red) / 255, green: Double(green) / 255,
            blue: Double(blue) / 255, alpha: 1)
}

let ink = color(31, 42, 59)
let secondary = color(66, 82, 107)
let arrow = color(82, 98, 125)
let paper = color(243, 245, 249)

func label(_ text: String, x: CGFloat, y: CGFloat, size: CGFloat,
           weight: NSFont.Weight = .regular, color: NSColor = ink, centered: Bool = false) {
    let string = NSAttributedString(string: text, attributes: [
        .font: NSFont.systemFont(ofSize: size, weight: weight),
        .foregroundColor: color,
    ])
    let bounds = string.size()
    string.draw(at: NSPoint(x: centered ? x - bounds.width / 2 : x,
                            y: CGFloat(height) - y - bounds.height / 2))
}

func drawBackground() {
    paper.setFill()
    NSRect(x: 0, y: 0, width: width, height: height).fill()
    label("Install Lunar", x: 300, y: 47, size: 30, weight: .semibold, centered: true)

    // Finder draws the icons and labels. Center the arrow on the icon row.
    let center = CGFloat(height) - 141
    let path = NSBezierPath()
    path.move(to: NSPoint(x: 268, y: center))
    path.line(to: NSPoint(x: 332, y: center))
    path.move(to: NSPoint(x: 318, y: center + 14))
    path.line(to: NSPoint(x: 332, y: center))
    path.line(to: NSPoint(x: 318, y: center - 14))
    path.lineWidth = 4
    path.lineCapStyle = .round
    path.lineJoinStyle = .round
    arrow.setStroke()
    path.stroke()

    label("Drag Lunar into Applications", x: 300, y: 246, size: 19,
          weight: .medium, color: secondary, centered: true)
    color(212, 219, 229).setFill()
    NSRect(x: 72, y: height - 281, width: 456, height: 1).fill()

    label("First launch", x: 72, y: 310, size: 18, weight: .semibold)
    label("This build is not notarized by Apple.", x: 72, y: 339, size: 15, color: secondary)
    label("If macOS blocks Lunar and you trust the source:", x: 72, y: 363, size: 15, color: secondary)

    let instructions = [
        "Open Lunar from Applications.",
        "Go to System Settings → Privacy & Security.",
        "Scroll down and click \"Open Anyway\" next to Lunar.",
    ]
    for (index, instruction) in instructions.enumerated() {
        let y = CGFloat(395 + 30 * index)
        color(222, 229, 239).setFill()
        NSBezierPath(ovalIn: NSRect(x: 72, y: CGFloat(height) - y - 10,
                                    width: 20, height: 20)).fill()
        label(String(index + 1), x: 82, y: y, size: 12, weight: .semibold, centered: true)
        label(instruction, x: 104, y: y, size: 15)
    }
}

for scale in [1, 2] {
    let bitmap = CGContext(
        data: nil, width: width * scale, height: height * scale,
        bitsPerComponent: 8, bytesPerRow: 0, space: CGColorSpace(name: CGColorSpace.sRGB)!,
        bitmapInfo: CGImageAlphaInfo.noneSkipLast.rawValue
    )!
    NSGraphicsContext.saveGraphicsState()
    NSGraphicsContext.current = NSGraphicsContext(cgContext: bitmap, flipped: false)
    bitmap.scaleBy(x: CGFloat(scale), y: CGFloat(scale))
    drawBackground()
    NSGraphicsContext.restoreGraphicsState()

    let name = scale == 1 ? "unsigned-background.png" : "unsigned-background@2x.png"
    try NSBitmapImageRep(cgImage: bitmap.makeImage()!).representation(using: .png, properties: [:])!
        .write(to: output.appendingPathComponent(name))
}

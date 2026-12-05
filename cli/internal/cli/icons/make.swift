// make.swift draws the PNGs in this folder, which cdrop shows in terminals that can draw images
// (icons.go). Run it on a Mac, from the cli folder:
//
//	swift internal/cli/icons/make.swift
//
// Each agent's mark is its glyph (glyphs/, black shapes on clear) in that agent's color from
// harnessMarks. The drop is drop.svg, a disk with a drop cut out of it, in the silver the Braille mark is
// drawn in.
import AppKit

let dir = "internal/cli/icons"

func color(_ hex: UInt32) -> CGColor {
    CGColor(srgbRed: CGFloat(hex >> 16 & 0xff) / 255, green: CGFloat(hex >> 8 & 0xff) / 255, blue: CGFloat(hex & 0xff) / 255, alpha: 1)
}

func canvas(_ px: Int, _ draw: (CGContext) -> Void) -> NSBitmapImageRep {
    let rep = NSBitmapImageRep(bitmapDataPlanes: nil, pixelsWide: px, pixelsHigh: px, bitsPerSample: 8, samplesPerPixel: 4, hasAlpha: true, isPlanar: false, colorSpaceName: .deviceRGB, bytesPerRow: 0, bitsPerPixel: 0)!
    NSGraphicsContext.saveGraphicsState()
    let ctx = NSGraphicsContext(bitmapImageRep: rep)!
    NSGraphicsContext.current = ctx
    draw(ctx.cgContext)
    NSGraphicsContext.restoreGraphicsState()
    return rep
}

func save(_ rep: NSBitmapImageRep, _ name: String) {
    try! rep.representation(using: .png, properties: [:])!.write(to: URL(fileURLWithPath: "\(dir)/\(name).png"))
}

// fill paints color through a mask: white in the mask is painted, black is left clear.
func fill(_ ctx: CGContext, _ px: Int, _ mask: CGImage, _ fill: UInt32) {
    let all = CGRect(x: 0, y: 0, width: px, height: px)
    ctx.clip(to: all, mask: mask)
    ctx.setFillColor(color(fill))
    ctx.fill(all)
}

// grayMask makes a grayscale mask from an image: its alpha, or with lightness, how light it is.
func grayMask(_ image: CGImage, lightness: Bool = false) -> CGImage {
    let w = image.width, h = image.height, all = CGRect(x: 0, y: 0, width: w, height: h)
    let ctx = CGContext(data: nil, width: w, height: h, bitsPerComponent: 8, bytesPerRow: 0, space: CGColorSpaceCreateDeviceGray(), bitmapInfo: CGImageAlphaInfo.none.rawValue)!
    ctx.setFillColor(gray: 0, alpha: 1)
    ctx.fill(all)
    if lightness {
        ctx.draw(image, in: all)
    } else {
        ctx.clip(to: all, mask: image)
        ctx.setFillColor(gray: 1, alpha: 1)
        ctx.fill(all)
    }
    return ctx.makeImage()!
}

// mark draws an agent's glyph in its color, as large as its box allows with a little room around it.
func mark(_ name: String, _ hex: UInt32) {
    let px = 96, margin = 9.0
    let glyph = NSImage(contentsOfFile: "\(dir)/glyphs/\(name).png")!
    let shape = canvas(px) { _ in
        glyph.draw(in: NSRect(x: margin, y: margin, width: Double(px) - 2 * margin, height: Double(px) - 2 * margin))
    }
    save(canvas(px) { fill($0, px, grayMask(shape.cgImage!), hex) }, name)
}

// The colors are harnessMarks' 256-color codes: 173, 255, 141, 215, 75, 111.
mark("claude", 0xd7875f)
mark("codex", 0xeeeeee)
mark("pi", 0xaf87ff)
mark("opencode", 0xffaf5f)
mark("muse", 0x5fafff)
mark("agy", 0x87afff)

// The drop: drop.svg with its color fixed (its own follows the browser's scheme), a white disk with the
// drop cut out, then silver where it was white.
var svg = try! String(contentsOfFile: "\(dir)/drop.svg", encoding: .utf8)
svg = svg.replacingOccurrences(of: #"<style>.*</style>"#, with: "<style>path{fill:#fff}</style>", options: .regularExpression)
let drop = NSImage(data: svg.data(using: .utf8)!)!
let px = 384
let white = canvas(px) { _ in drop.draw(in: NSRect(x: 0, y: 0, width: px, height: px)) }
save(canvas(px) { fill($0, px, grayMask(white.cgImage!, lightness: true), 0xbcbcbc) }, "drop") // 256-color 250, ansiSilver

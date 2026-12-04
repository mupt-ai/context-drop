// make.swift draws the PNGs in this folder, which cdrop shows in terminals that can draw images
// (icons.go). Run it on a Mac with Rex installed, from the cli folder:
//
//	swift internal/cli/icons/make.swift
//
// The agents' glyphs are Rex's (its SuperBlockIcons bundle), set on a tile in each agent's color from
// harnessMarks; Muse's glyph, which Rex has none of, is the landing page's. The drop is drop.svg, the
// browser tab's mark before the dari.dev rebrand, in the silver the Braille mark is drawn in, with the
// drop cut out.
import AppKit

let dir = "internal/cli/icons"
let rex = Bundle(path: "/Applications/Rex.app/Contents/Resources/SuperBlockIcons_SuperBlockIcons.bundle")!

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

// draw fits an image into rect, keeping its shape.
func draw(_ img: NSImage, in rect: CGRect) {
    let k = min(rect.width / img.size.width, rect.height / img.size.height)
    let w = img.size.width * k, h = img.size.height * k
    img.draw(in: NSRect(x: rect.midX - w / 2, y: rect.midY - h / 2, width: w, height: h))
}

// tile is a rounded square in the agent's color with its glyph on it, white or, on a light tile, near
// black. It leaves a margin, so tiles on lines one under the other do not touch.
func tile(_ glyph: NSImage, _ fill: UInt32, _ name: String) {
    let px = 96, margin = 8.0, size = Double(px) - 2 * margin
    let lum = 0.2126 * Double(fill >> 16 & 0xff) + 0.7152 * Double(fill >> 8 & 0xff) + 0.0722 * Double(fill & 0xff)
    let ink = lum > 180 ? color(0x1c1c1c) : color(0xffffff)
    // The glyph alone, as a mask: Rex's glyphs are black shapes it colors itself.
    let mask = canvas(px) { _ in draw(glyph, in: CGRect(x: margin + size * 0.2, y: margin + size * 0.2, width: size * 0.6, height: size * 0.6)) }
    let rep = canvas(px) { ctx in
        let rect = CGRect(x: margin, y: margin, width: size, height: size)
        ctx.addPath(CGPath(roundedRect: rect, cornerWidth: size * 0.24, cornerHeight: size * 0.24, transform: nil))
        ctx.setFillColor(color(fill))
        ctx.fillPath()
        ctx.saveGState()
        ctx.clip(to: CGRect(x: 0, y: 0, width: px, height: px), mask: mask.cgImage!.alphaOnly())
        ctx.setFillColor(ink)
        ctx.fill(CGRect(x: 0, y: 0, width: px, height: px))
        ctx.restoreGState()
    }
    save(rep, name)
}

extension CGImage {
    // alphaOnly is the image's alpha as a grayscale mask, white where it is opaque.
    func alphaOnly() -> CGImage {
        let ctx = CGContext(data: nil, width: width, height: height, bitsPerComponent: 8, bytesPerRow: 0, space: CGColorSpaceCreateDeviceGray(), bitmapInfo: CGImageAlphaInfo.none.rawValue)!
        ctx.setFillColor(gray: 0, alpha: 1)
        ctx.fill(CGRect(x: 0, y: 0, width: width, height: height))
        ctx.setBlendMode(.normal)
        // Draw the image white through its own alpha.
        ctx.clip(to: CGRect(x: 0, y: 0, width: width, height: height), mask: self)
        ctx.setFillColor(gray: 1, alpha: 1)
        ctx.fill(CGRect(x: 0, y: 0, width: width, height: height))
        return ctx.makeImage()!
    }
}

// glyph is the agent's glyph alone in its color, as large as its box allows with a little room around.
func glyph(_ glyph: NSImage, _ fill: UInt32, _ name: String) {
    let px = 96, margin = 9.0
    let mask = canvas(px) { _ in draw(glyph, in: CGRect(x: margin, y: margin, width: Double(px) - 2 * margin, height: Double(px) - 2 * margin)) }
    let rep = canvas(px) { ctx in
        ctx.clip(to: CGRect(x: 0, y: 0, width: px, height: px), mask: mask.cgImage!.alphaOnly())
        ctx.setFillColor(color(fill))
        ctx.fill(CGRect(x: 0, y: 0, width: px, height: px))
    }
    save(rep, name)
}

// mark draws each agent's mark: the glyph alone, or with --tiles on a tile.
let mark = CommandLine.arguments.contains("--tiles") ? tile : glyph

func rexGlyph(_ name: String) -> NSImage { rex.image(forResource: "block-glyph-\(name)")! }

// The tile colors are harnessMarks' 256-color codes: 173, 255, 141, 215, 75, 111.
mark(rexGlyph("claude"), 0xd7875f, "claude")
mark(rexGlyph("codex"), 0xeeeeee, "codex")
mark(rexGlyph("pi"), 0xaf87ff, "pi")
mark(rexGlyph("opencode"), 0xffaf5f, "opencode")
mark(NSImage(contentsOfFile: "internal/orgserver/web/logos/muse.svg")!, 0x5fafff, "muse")
mark(rexGlyph("antigravity"), 0x87afff, "agy")

// The drop: drop.svg with its color fixed (its own follows the browser's scheme), a white disk with the
// drop cut out, then made silver where it was light and clear elsewhere.
var svg = try! String(contentsOfFile: "\(dir)/drop.svg", encoding: .utf8)
svg = svg.replacingOccurrences(of: #"<style>.*</style>"#, with: "<style>path{fill:#fff}</style>", options: .regularExpression)
let dropSVG = NSImage(data: svg.data(using: .utf8)!)!
let px = 384
let lit = canvas(px) { _ in draw(dropSVG, in: CGRect(x: 0, y: 0, width: px, height: px)) }
let drop = canvas(px) { ctx in
    ctx.clip(to: CGRect(x: 0, y: 0, width: px, height: px), mask: lit.cgImage!.luminance())
    ctx.setFillColor(color(0xbcbcbc)) // 256-color 250, ansiSilver
    ctx.fill(CGRect(x: 0, y: 0, width: px, height: px))
}
save(drop, "drop")

extension CGImage {
    // luminance is the image's lightness as a grayscale mask, black where it is clear.
    func luminance() -> CGImage {
        let ctx = CGContext(data: nil, width: width, height: height, bitsPerComponent: 8, bytesPerRow: 0, space: CGColorSpaceCreateDeviceGray(), bitmapInfo: CGImageAlphaInfo.none.rawValue)!
        ctx.setFillColor(gray: 0, alpha: 1)
        ctx.fill(CGRect(x: 0, y: 0, width: width, height: height))
        ctx.draw(self, in: CGRect(x: 0, y: 0, width: width, height: height))
        return ctx.makeImage()!
    }
}

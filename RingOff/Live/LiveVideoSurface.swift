import AVFoundation
import SwiftUI

/// Hosts the live player's display layer. The layer outlives SwiftUI's view
/// updates because the player owns it.
struct LiveVideoSurface: UIViewRepresentable {
    let layer: AVSampleBufferDisplayLayer

    func makeUIView(context: Context) -> Surface {
        let view = Surface()
        view.host(layer)
        return view
    }

    func updateUIView(_ view: Surface, context: Context) {
        view.host(layer)
    }

    final class Surface: UIView {
        private var hosted: AVSampleBufferDisplayLayer?

        func host(_ layer: AVSampleBufferDisplayLayer) {
            guard hosted !== layer else { return }
            hosted?.removeFromSuperlayer()
            self.layer.addSublayer(layer)
            hosted = layer
            isAccessibilityElement = true
            accessibilityLabel = "Live camera video"
            accessibilityTraits = .image
            setNeedsLayout()
        }

        override func layoutSubviews() {
            super.layoutSubviews()
            CATransaction.begin()
            CATransaction.setDisableActions(true)
            hosted?.frame = bounds
            CATransaction.commit()
        }
    }
}

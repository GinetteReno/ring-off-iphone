# Ring Off for iPhone

A Ring doorbell on your iPhone, minus the subscription.

This is an unofficial app for [Ring Off](https://github.com/m4rcelnoel/ring-off), which runs your doorbell from a box at home. Ring Off gives you a web page. This gives you an app.

- Live video with sound
- Talk to whoever's at the door
- Alerts that say "Doorbell rang at Front Door" and open the camera when you tap them
- Clips: watch, swipe to delete, hold to save to Photos
- Battery and Wi-Fi, with an honest "updated 2 hrs ago"

Built around one battery doorbell and one Raspberry Pi. Yours may need a nudge.

On Android? [There's one for that too.](https://github.com/GinetteReno/ring-off-android)

## You'll need

- A [Ring Off](https://github.com/m4rcelnoel/ring-off) server that already shows your doorbell in a browser. Their [install guide](https://m4rcelnoel.github.io/ring-off/docs/guide/installation) gets you there.
- A Mac with [Xcode](https://developer.apple.com/xcode/).
- An [Apple developer account](https://developer.apple.com/programs/). The paid kind, because alerts use push.

There's no App Store version. You build it yourself.

## Build

1. Clone this repo.
2. `cp Config/Local.example.xcconfig Config/Local.xcconfig`
3. In that file, put your [team ID](https://developer.apple.com/help/account/basics/locate-your-team-id/), a bundle ID of your own (say `com.yourname.ringoff`) and your server's address.
4. Open `RingOff.xcodeproj`, plug in your phone, pick it at the top of the window and press Run.

## The server side

Video, clips and battery work with Ring Off as it comes. The rest needs a hand:

- [relay/](relay/) gets alerts onto your lock screen
- [intercom/](intercom/) makes Talk work
- [recorder/](recorder/) gives clips their sound back

Not affiliated with Ring, Amazon, or the Ring Off project. Ring is Amazon's trademark. MIT.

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

A working Ring Off server, a Mac with Xcode, and an Apple developer account. There's no App Store version. You build it yourself.

## Build

    cp Config/Local.example.xcconfig Config/Local.xcconfig

Put your team ID, a bundle ID and your server's address in that file, open `RingOff.xcodeproj`, and run it on your phone.

## The server side

Video, clips and battery work with Ring Off as it comes. The rest needs a hand:

- [relay/](relay/) gets alerts onto your lock screen
- [intercom/](intercom/) makes Talk work
- [recorder/](recorder/) gives clips their sound back

Not affiliated with Ring, Amazon, or the Ring Off project. Ring is Amazon's trademark. MIT.

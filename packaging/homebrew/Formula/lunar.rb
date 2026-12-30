class Lunar < Formula
  desc "Local board for managing work with coding agents"
  homepage "https://github.com/apogeedev/lunar"
  url "https://github.com/apogeedev/lunar.git",
      revision: "ad9b942ecd8cd6fe547d536e40165a903bad7099"
  version "2.2.2"
  license "MIT"

  depends_on "go" => :build
  depends_on arch: :arm64
  depends_on macos: :ventura

  # Homebrew's cleaner must leave the signed app and its resources as built.
  skip_clean "libexec/Lunar.app"

  # Go downloads modules verified by go.sum. Both builders need the module cache
  # for license collection, so keep it available through the entire build.
  allow_network_access! :build

  def install
    ENV["GOENV"] = "off"
    ENV["GOWORK"] = "off"
    ENV["GOTOOLCHAIN"] = "local"
    ENV["GOPATH"] = buildpath/"bin/go"
    ENV["GOCACHE"] = buildpath/"bin/go-cache"

    system "make", "app"
    system "tools/relay.sh", "--verify", "bin/Lunar.app/Contents/Resources/relay"
    libexec.install "bin/Lunar.app"
    cp tap.path/"lunar-install", "bin/lunar-install"
    bin.install "bin/lunar-install"
  end

  def caveats
    <<~EOS
      Run lunar-install to copy Lunar.app to /Applications, then open Lunar
      from Finder or Spotlight. Quit Lunar before replacing an existing copy.
    EOS
  end

  test do
    app = libexec/"Lunar.app"
    executable = app/"Contents/MacOS/Lunar"
    plist = app/"Contents/Info.plist"
    resources = app/"Contents/Resources"
    assert_predicate bin/"lunar-install", :executable?
    assert_predicate executable, :executable?
    assert_equal "io.github.apogeedev.lunar",
                 Utils.safe_popen_read("/usr/bin/plutil", "-extract", "CFBundleIdentifier", "raw", plist).strip
    app_version = Utils.safe_popen_read("/usr/bin/plutil", "-extract", "CFBundleShortVersionString", "raw", plist)
    assert_equal version.to_s, app_version.strip
    assert_equal "arm64", Utils.safe_popen_read("/usr/bin/lipo", "-archs", executable).strip
    assert_match "MIT License", (resources/"LICENSE").read
    assert_match "Lunar includes", (resources/"ThirdPartyNotices.txt").read
    assert_predicate resources/"relay/manifest.json", :file?
    assert_predicate resources/"relay/ThirdPartyNotices.txt", :file?
    %w[amd64 arm64].each do |arch|
      system "/usr/bin/gzip", "-t", resources/"relay/lunar-relay-linux-#{arch}.gz"
    end
    system "/usr/bin/codesign", "--verify", "--strict", "--deep", app
  end
end

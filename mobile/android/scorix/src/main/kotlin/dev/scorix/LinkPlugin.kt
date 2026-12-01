package dev.scorix

internal class LinkPlugin : LinkPluginBase() {
    override fun launch(req: Empty, reply: Reply<LinkUrl>) = reply.resolve(LinkUrl(url = ScorixHost.launchLink))
}

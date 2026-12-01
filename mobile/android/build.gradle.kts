import groovy.json.JsonOutput
import groovy.json.JsonSlurper
import javax.xml.parsers.DocumentBuilderFactory
import org.gradle.api.artifacts.ExternalModuleDependency
import org.gradle.api.artifacts.component.ModuleComponentIdentifier
import org.w3c.dom.Element

val androidNs = "http://schemas.android.com/apk/res/android"

fun manifestEntries(file: File): Pair<Set<String>, Set<String>> {
    val f = DocumentBuilderFactory.newInstance().apply { isNamespaceAware = true }
    val root = f.newDocumentBuilder().parse(file).documentElement
    val pkg = root.getAttribute("package")
    val perms = sortedSetOf<String>()
    val comps = sortedSetOf<String>()
    for (tag in listOf("uses-permission", "uses-permission-sdk-23")) {
        val list = root.getElementsByTagName(tag)
        for (i in 0 until list.length) perms += (list.item(i) as Element).getAttributeNS(androidNs, "name")
    }
    for (kind in listOf("activity", "activity-alias", "provider", "receiver", "service")) {
        val list = root.getElementsByTagName(kind)
        for (i in 0 until list.length) {
            val e = list.item(i) as Element
            if (e.parentNode.nodeName != "application") continue
            if (e.getAttributeNS("http://schemas.android.com/tools", "node") == "remove") continue
            var name = e.getAttributeNS(androidNs, "name")
            if (name.startsWith(".")) name = pkg + name
            comps += (if (kind == "activity-alias") "activity" else kind) + " " + name
        }
    }
    return perms to comps
}

subprojects {
    pluginManager.withPlugin("com.android.library") {
        val module = this@subprojects
        tasks.register("manifestEntries") {
            dependsOn("processReleaseManifest")
            val out = layout.buildDirectory.file("scorix/manifest-entries.json")
            outputs.file(out)
            outputs.upToDateWhen { false }
            doLast {
                val own = module.layout.buildDirectory.dir("intermediates/merged_manifest/release").get().asFile
                    .walkTopDown().first { it.name == "AndroidManifest.xml" }
                val files = mutableListOf(own)
                files += module.configurations.getByName("releaseRuntimeClasspath").incoming.artifactView {
                    attributes { attribute(Attribute.of("artifactType", String::class.java), "android-manifest") }
                    componentFilter { it is ModuleComponentIdentifier }
                }.files.files
                val perms = sortedSetOf<String>()
                val comps = sortedSetOf<String>()
                for (f in files) manifestEntries(f).let { perms += it.first; comps += it.second }
                val deps = module.configurations.getByName("implementation").dependencies
                    .filterIsInstance<ExternalModuleDependency>().map { "${it.group}:${it.name}:${it.version}" }.sorted()
                out.get().asFile.writeText(JsonOutput.toJson(mapOf("dependencies" to deps, "permissions" to perms.toList(), "components" to comps.toList())))
            }
        }
    }
}

tasks.register("manifestInventory") {
    val modules = subprojects.filter { it.name == "scorix" || it.name.startsWith("scorix-") }
    dependsOn(modules.map { "${it.path}:manifestEntries" })
    outputs.upToDateWhen { false }
    doLast {
        val target = file(findProperty("inventory")?.toString() ?: "manifest-inventory.json")
        @Suppress("UNCHECKED_CAST")
        val old = if (file("manifest-inventory.json").exists()) {
            (JsonSlurper().parse(file("manifest-inventory.json")) as Map<String, Any?>)["modules"] as Map<String, Map<String, Any?>>
        } else {
            emptyMap()
        }
        @Suppress("UNCHECKED_CAST")
        val read = modules.associate {
            it.name to (JsonSlurper().parse(it.layout.buildDirectory.file("scorix/manifest-entries.json").get().asFile) as Map<String, List<String>>)
        }
        val core = read.getValue("scorix")
        val out = sortedMapOf<String, Any?>()
        for ((name, e) in read) {
            val entry = linkedMapOf<String, Any?>(
                "dependencies" to e.getValue("dependencies"),
                "permissions" to if (name == "scorix") e.getValue("permissions") else e.getValue("permissions") - core.getValue("permissions").toSet(),
                "components" to if (name == "scorix") e.getValue("components") else e.getValue("components") - core.getValue("components").toSet(),
            )
            old[name]?.get("removed")?.let { entry["removed"] = it }
            out[name] = entry
        }
        val json = JsonOutput.prettyPrint(JsonOutput.toJson(mapOf("modules" to out))).replace(Regex("""\[\s+]"""), "[]")
        target.parentFile.mkdirs()
        target.writeText(json + "\n")
        println("wrote ${target.path}")
    }
}

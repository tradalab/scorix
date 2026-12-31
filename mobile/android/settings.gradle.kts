pluginManagement {
    repositories {
        google()
        mavenCentral()
        gradlePluginPortal()
    }
    plugins {
        id("com.android.application") version "8.7.3"
        id("com.android.library") version "8.7.3"
        id("org.jetbrains.kotlin.android") version "2.0.21"
    }
}

dependencyResolutionManagement {
    repositoriesMode.set(RepositoriesMode.FAIL_ON_PROJECT_REPOS)
    repositories {
        google()
        mavenCentral()
    }
}

rootProject.name = "scorix-android"
include(":scorix", ":scorix-biometric", ":scorix-bluetooth", ":scorix-foreground", ":scorix-googlesignin", ":scorix-location", ":scorix-notification", ":scorix-play", ":scorix-recorder", ":scorix-scanner", ":scorix-widget", ":scorix-work")
// The example app is local-only (gitignored).
if (file("example").exists()) include(":example")

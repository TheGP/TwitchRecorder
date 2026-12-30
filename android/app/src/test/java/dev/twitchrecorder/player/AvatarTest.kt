package dev.twitchrecorder.player

import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Test

class AvatarTest {
    @Test fun channelNamesMatchDesktop() {
        assertEquals("n_y_x_official", avatarLogin("nyx-2026-05-01-2.ts"))
        assertEquals("some_name", avatarLogin("Some_Name-01-05-2026.TS"))
        assertNull(avatarLogin("../private-2026-05-01.ts"))
        assertNull(avatarLogin("personal file.ts"))
    }

    @Test fun acceptOnlyTwitchProfileImages() {
        val image = "https://static-cdn.jtvnw.net/jtv_user_pictures/example.png"
        assertEquals(image, avatarUrl("""<meta property="og:image" content="$image">"""))
        assertEquals(image, avatarUrl("""<META content='$image' name='twitter:image'>"""))
        assertNull(avatarUrl("""<meta property="og:image" content="https://static-cdn.jtvnw.net.example.com/jtv_user_pictures/x">"""))
        assertNull(avatarUrl("""<meta property="og:image" content="http://static-cdn.jtvnw.net/jtv_user_pictures/x">"""))
        assertNull(avatarUrl("""<meta property="og:image" content="https://static-cdn.jtvnw.net/other/x">"""))
    }
}

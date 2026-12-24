import com.productscience.cosmosJson
import com.productscience.data.AccountWrapper
import org.assertj.core.api.Assertions.assertThat
import org.junit.jupiter.api.Tag
import org.junit.jupiter.api.Test
import java.math.BigInteger

@Tag("exclude")
class AccountSerializationTests {
    @Test
    fun `module account with a uint64 account number above Long range parses`() {
        // `inferenced query auth module-account gov --output json` on cosmos-sdk v0.55.0-ps1
        val output =
            """
            {
              "account": {
                "type": "/cosmos.auth.v1beta1.ModuleAccount",
                "value": {
                  "account_number": 14541275249009342428,
                  "address": "gonka10d07y265gmmuvt4z0w9aw880jnsr700j2h5m33",
                  "name": "gov",
                  "permissions": ["burner"],
                  "public_key": "",
                  "sequence": 0
                }
              }
            }
            """.trimIndent()

        val account = cosmosJson.fromJson(output, AccountWrapper::class.java).account.value

        assertThat(account.address).isEqualTo("gonka10d07y265gmmuvt4z0w9aw880jnsr700j2h5m33")
        assertThat(account.accountNumber).isEqualTo(BigInteger("14541275249009342428"))
    }
}

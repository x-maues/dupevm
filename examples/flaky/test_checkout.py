"""A checkout test with a classic timing bug: it starts the discount lookup
in the background, sleeps 50ms, and assumes the lookup is done by then.
The lookup usually takes ~20ms, but sometimes it's slower, and then the
test sees the order without its discount and fails. About 1 run in 12."""

import random
import sqlite3
import threading
import time
import unittest


class Order:
    def __init__(self, prices):
        self.subtotal = sum(prices)
        self.discount = 0

    def apply_discount_async(self):
        def lookup():
            # stands in for a call to a pricing service
            time.sleep(random.expovariate(1 / 0.020))
            self.discount = self.subtotal // 10

        threading.Thread(target=lookup, daemon=True).start()

    @property
    def total(self):
        return self.subtotal - self.discount


class TestCheckout(unittest.TestCase):
    def test_order_total(self):
        db = sqlite3.connect("shop.db")
        prices = [c for (c,) in db.execute("SELECT cents FROM products ORDER BY id LIMIT 40")]
        order = Order(prices)
        order.apply_discount_async()
        time.sleep(0.050)  # the bug: "should be enough time"
        self.assertEqual(order.total, sum(prices) - sum(prices) // 10, "order total mismatch")


if __name__ == "__main__":
    unittest.main()

"""Builds the shop database the test reads. Slow on purpose, like real
setup (migrations, fixtures): dupe flake runs it once, not once per run."""

import random
import sqlite3

db = sqlite3.connect("shop.db")
db.execute("CREATE TABLE products (id INTEGER PRIMARY KEY, name TEXT, cents INTEGER)")
rng = random.Random(1)
for batch in range(120):
    db.executemany(
        "INSERT INTO products (name, cents) VALUES (?, ?)",
        ((f"item-{batch}-{i}", rng.randint(100, 9999)) for i in range(25_000)),
    )
db.execute("CREATE INDEX by_name ON products (name)")
db.commit()
print("seeded", db.execute("SELECT count(*) FROM products").fetchone()[0], "products")

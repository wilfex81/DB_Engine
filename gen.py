import random

random.seed(1)
N = 100000   # can be raised
BATCH = 500
depts = ["Engineering", "Finance", "Marketing", "HR", "Operations"]  # index is n % 5

with open("employees.sql", "w") as f:
    f.write("""CREATE TABLE employees (
    id INT PRIMARY KEY,
    first_name TEXT,
    last_name TEXT,
    email TEXT,
    department TEXT,
    salary TEXT,
    hire_date INT,
    created_at INT
);
""")
    for start in range(1, N + 1, BATCH):
        rows = []
        for n in range(start, min(start + BATCH, N + 1)):
            salary = f"{random.uniform(30000, 100000):.2f}"
            hired = random.randint(0, 4000)  # days after 2015-01-01
            rows.append(f"({n}, 'FirstName_{n}', 'LastName_{n}', 'employee_{n}@example.com', '{depts[n % 5]}', '{salary}', {hired}, {hired})")
        f.write("INSERT INTO employees VALUES\n" + ",\n".join(rows) + ";\n")
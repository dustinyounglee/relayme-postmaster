package engine

import (
	"crypto/rand"
	"database/sql"
	"errors"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/crypto/bcrypt"
)

const orgSchema = `
CREATE TABLE company(id INTEGER PRIMARY KEY CHECK(id=1), name TEXT NOT NULL);
INSERT INTO company VALUES(1,'Postmaster');
CREATE TABLE departments(id INTEGER PRIMARY KEY, name TEXT NOT NULL, parent INTEGER REFERENCES departments);
CREATE UNIQUE INDEX siblings ON departments(ifnull(parent,0),name);
CREATE TABLE staff(id INTEGER PRIMARY KEY, login TEXT UNIQUE NOT NULL, name TEXT NOT NULL, department INTEGER NOT NULL REFERENCES departments, role TEXT NOT NULL CHECK(role IN ('admin','manager','member')), hash TEXT NOT NULL, active INTEGER NOT NULL DEFAULT 1);
ALTER TABLE mailboxes ADD COLUMN owner INTEGER REFERENCES staff;
CREATE TABLE shares(address TEXT REFERENCES mailboxes(address), reader INTEGER REFERENCES staff, PRIMARY KEY(address,reader));
PRAGMA user_version=2;`

var ErrForbidden = errors.New("access denied")
var ErrExpired = errors.New("inactive employee")
var loginName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{2,63}$`)

type Department struct {
	ID, Parent int64
	Name       string
}
type Employee struct {
	ID, Department    int64
	Name, Login, Role string
}
type Assignment struct {
	Address          string
	Owner            int64
	Readers          []int64
	Readable, Manage bool
}
type Organization struct {
	Name, Role  string
	Me          int64
	Departments []Department
	Employees   []Employee
	Boxes       []Assignment
}
type OrgChange struct {
	Action, Name, Login, Password, Role, Address string
	ID, Department, Target                       int64
}

func (e *Engine) EmployeeLogin(login, password string) (int64, bool) {
	var id int64
	var hash string
	if len(password) > 72 || e.db.QueryRow(`SELECT id,hash FROM staff WHERE login=? AND active=1`, login).Scan(&id, &hash) != nil {
		return 0, false
	}
	return id, bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil
}

func collect[T any](tx *sql.Tx, query string, scan func(*sql.Rows, *T) error) ([]T, error) {
	rows, err := tx.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []T{}
	for rows.Next() {
		var v T
		if err = scan(rows, &v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// Read policy and objects in the same snapshot. ID zero is reserved for the installer.
func organization(tx *sql.Tx, id int64) (o Organization, err error) {
	o.Me = id
	o.Role = "root"
	var dept int64
	if id != 0 {
		err = tx.QueryRow(`SELECT role,department FROM staff WHERE id=? AND active=1`, id).Scan(&o.Role, &dept)
		if errors.Is(err, sql.ErrNoRows) {
			err = ErrExpired
		}
		if err != nil {
			return
		}
	}
	if err = tx.QueryRow(`SELECT name FROM company`).Scan(&o.Name); err != nil {
		return
	}
	all := o.Role == "root" || o.Role == "admin"
	if o.Role != "member" {
		o.Departments, err = collect(tx, `SELECT id,ifnull(parent,0),name FROM departments ORDER BY id`, func(r *sql.Rows, d *Department) error { return r.Scan(&d.ID, &d.Parent, &d.Name) })
		if err != nil {
			return
		}
		o.Employees, err = collect(tx, `SELECT id,department,name,login,role FROM staff WHERE active=1 ORDER BY id`, func(r *sql.Rows, u *Employee) error { return r.Scan(&u.ID, &u.Department, &u.Name, &u.Login, &u.Role) })
		if err != nil {
			return
		}
		if !all {
			// Parents are immutable and always created before their children.
			scope := map[int64]bool{dept: true}
			for _, d := range o.Departments {
				if scope[d.Parent] {
					scope[d.ID] = true
				}
			}
			o.Departments = slices.DeleteFunc(o.Departments, func(d Department) bool { return !scope[d.ID] })
			o.Employees = slices.DeleteFunc(o.Employees, func(u Employee) bool { return !scope[u.Department] })
		}
	}
	boxes, err := collect(tx, `SELECT address,ifnull(owner,0),enabled FROM mailboxes ORDER BY id`, func(r *sql.Rows, b *Assignment) error { return r.Scan(&b.Address, &b.Owner, &b.Readable) })
	if err != nil {
		return o, err
	}
	readers := map[string][]int64{}
	rows, err := tx.Query(`SELECT address,reader FROM shares ORDER BY reader`)
	if err != nil {
		return o, err
	}
	defer rows.Close()
	for rows.Next() {
		var addr string
		var uid int64
		if err = rows.Scan(&addr, &uid); err != nil {
			return
		}
		readers[addr] = append(readers[addr], uid)
	}
	if err = rows.Err(); err != nil {
		return
	}
	for _, b := range boxes {
		b.Readable = b.Readable && id != 0 && (b.Owner == id || slices.Contains(readers[b.Address], id))
		b.Manage = o.Role == "root" || (o.Role == "manager" || o.Role == "admin") && b.Owner == id
		if !b.Manage && !b.Readable {
			continue
		}
		if b.Manage {
			for _, uid := range readers[b.Address] {
				if o.employee(uid) != nil {
					b.Readers = append(b.Readers, uid)
				}
			}
		} else {
			b.Owner = 0
		}
		o.Boxes = append(o.Boxes, b)
	}
	return
}

func (o Organization) employee(id int64) *Employee {
	for i := range o.Employees {
		if o.Employees[i].ID == id {
			return &o.Employees[i]
		}
	}
	return nil
}

func (o Organization) box(address string) *Assignment {
	for i := range o.Boxes {
		if o.Boxes[i].Address == address {
			return &o.Boxes[i]
		}
	}
	return nil
}

func (e *Engine) Organization(id int64) (Organization, error) {
	tx, err := e.db.Begin()
	if err != nil {
		return Organization{}, err
	}
	defer tx.Rollback()
	return organization(tx, id)
}

func (e *Engine) ChangeOrganization(id int64, c OrgChange) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	tx, err := e.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	o, err := organization(tx, id)
	if err != nil {
		return err
	}
	root := o.Role == "root"
	if !root && o.Role != "admin" && c.Action != "share" && c.Action != "unshare" {
		return ErrForbidden
	}
	c.Name = strings.TrimSpace(c.Name)
	if c.Action == "company" || c.Action == "department" || c.Action == "employee" {
		if c.Name == "" || len(c.Name) > 128 || strings.ContainsAny(c.Name, "\r\n\x00") {
			return ErrInvalid
		}
	}
	b := o.box(c.Address)
	u := o.employee(c.ID)
	target := o.employee(c.Target)
	switch c.Action {
	case "company":
		_, err = tx.Exec(`UPDATE company SET name=?`, c.Name)
	case "department":
		if c.ID != 0 {
			if !slices.ContainsFunc(o.Departments, func(d Department) bool { return d.ID == c.ID }) {
				return ErrMissing
			}
			_, err = tx.Exec(`UPDATE departments SET name=? WHERE id=?`, c.Name, c.ID)
		} else {
			_, err = tx.Exec(`INSERT INTO departments(name,parent) VALUES(?,nullif(?,0))`, c.Name, c.Department)
		}
	case "employee":
		if c.Role != "admin" && c.Role != "member" && c.Role != "manager" {
			return ErrInvalid
		}
		if !root && (c.Role == "admin" || u != nil && u.Role == "admin") {
			return ErrForbidden
		}
		if c.ID != 0 {
			if u == nil {
				return ErrMissing
			}
			if c.Password != "" || c.Login != "" {
				return ErrInvalid
			}
			// Department transfers must not silently carry delegated access.
			if u.Department != c.Department {
				if _, err = tx.Exec(`DELETE FROM shares WHERE reader=? OR address IN (SELECT address FROM mailboxes WHERE owner=?)`, u.ID, u.ID); err != nil {
					return err
				}
			}
			_, err = tx.Exec(`UPDATE staff SET name=?,department=?,role=? WHERE id=?`, c.Name, c.Department, c.Role, c.ID)
		} else {
			if !loginName.MatchString(c.Login) || !validPassword(c.Password) || len(c.Password) < 12 || strings.TrimSpace(c.Password) == "" {
				return ErrInvalid
			}
			var hash []byte
			hash, err = bcrypt.GenerateFromPassword([]byte(c.Password), 12)
			if err == nil {
				_, err = tx.Exec(`INSERT INTO staff(name,department,role,login,hash) VALUES(?,?,?,?,?)`, c.Name, c.Department, c.Role, c.Login, string(hash))
			}
		}
	case "share", "unshare":
		if b == nil || !b.Manage || target == nil || c.Target == b.Owner || id == c.Target {
			return ErrForbidden
		}
		if c.Action == "share" {
			_, err = tx.Exec(`INSERT OR IGNORE INTO shares VALUES(?,?)`, b.Address, c.Target)
		} else {
			_, err = tx.Exec(`DELETE FROM shares WHERE address=? AND reader=?`, b.Address, c.Target)
		}
	case "assign", "depart":
		if !root {
			return ErrForbidden
		}
		if target == nil {
			return ErrInvalid
		}
		if c.Action == "assign" {
			if b == nil {
				return ErrMissing
			}
			if b.Owner == target.ID {
				return ErrConflict
			}
		} else if u == nil || u.ID == target.ID {
			return ErrInvalid
		}
		for _, box := range o.Boxes {
			if c.Action == "assign" && box.Address != c.Address || c.Action == "depart" && box.Owner != c.ID {
				continue
			}
			// Rotate before committing ownership. On persistence failure the old
			// credential stays revoked; a root reset can restore protocol access.
			if box.Owner != 0 {
				if err = e.setPassword(box.Address, rand.Text()); err != nil {
					return err
				}
				e.sessions.revoke(account(box.Address))
			}
			if _, err = tx.Exec(`UPDATE mailboxes SET owner=? WHERE address=?`, target.ID, box.Address); err != nil {
				return err
			}
			if _, err = tx.Exec(`DELETE FROM shares WHERE address=? AND reader IN (?,?)`, box.Address, target.ID, box.Owner); err != nil {
				return err
			}
		}
		if c.Action == "depart" {
			if _, err = tx.Exec(`DELETE FROM shares WHERE reader=?`, c.ID); err != nil {
				return err
			}
			_, err = tx.Exec(`UPDATE staff SET active=0,hash='' WHERE id=?`, c.ID)
		}
	default:
		return ErrInvalid
	}
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint") {
			return ErrConflict
		}
		if strings.Contains(err.Error(), "FOREIGN KEY constraint") {
			return ErrInvalid
		}
		return err
	}
	return tx.Commit()
}
